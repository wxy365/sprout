package rpc

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/wxy365/basal/cfg/def"
	"github.com/wxy365/basal/errs"
	"github.com/wxy365/basal/log"
	sp "github.com/wxy365/sprout"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Server 是一个 gRPC 服务端实例。它随应用一起启动，随应用一起停止。
//
// See server.go for the implementation.
type Server struct {
	// Name 是服务端名称，用于挂载服务与配置匹配。
	Name string
	// Port 是监听端口，0 表示由系统分配。
	Port uint16
	// CertFile 是 TLS 证书文件路径，与 KeyFile 同时设置时启用 TLS。
	CertFile string
	// KeyFile 是 TLS 私钥文件路径。
	KeyFile string
	// Debug 打开方法级的调试日志。
	Debug bool
	// ShutdownTimeout 是优雅停止的等待时长。
	ShutdownTimeout time.Duration
	// Registry 是服务注册中心。为 nil 时该服务端不向注册中心登记自己。
	Registry Registry
	// RegistryStrict 为 true 时，登记失败即启动失败。
	// 默认 false，即登记失败只告警，服务照常启动。
	RegistryStrict bool
	// RegistryIP 是向注册中心登记的 IP。为空时从监听地址推导。
	RegistryIP string

	mu sync.Mutex
	// services 是挂载到该服务端的服务。
	services []*Service
	// server 是底层的 grpc 服务端。
	server *grpc.Server
	// addr 是服务端实际监听的地址。
	addr string
	// registered 是已登记的实例，键为 gRPC 服务名。
	registered map[string]Instance
	// stopped 表示服务端已经停止。停止之后才到达的登记会被立即注销，
	// 避免实例留在注册中心里变成没人认领的僵尸实例。
	stopped bool
	// outboundIP 探测本机出站地址的函数，默认用 localOutboundIP。
	// 留成字段是为了让测试能注入一次失败的探测。
	// 它在服务端启动之前设定，之后只读；读取时持 s.mu，与本文件其余共享字段一致。
	outboundIP func() (string, error)
	// registryWarned 表示注册中心配置不合法的情况已经告警过。
	// newServer 与 Start 各读一次配置，同一份非法配置会被读到两次，
	// 只告警一次能免掉重复的噪音。它在服务端启动之前设定，之后只读；
	// 读取时持 s.mu，与本文件其余共享字段一致。
	registryWarned bool
}

// serverCfg 是 app.grpc_servers 配置项。
type serverCfg struct {
	Name            string       `map:"name"`
	Port            uint16       `map:"port"`
	CertFile        string       `map:"cert_file"`
	KeyFile         string       `map:"key_file"`
	Debug           *bool        `map:"debug"`
	ShutdownTimeout uint64       `map:"shutdown_timeout"`
	Registry        *registryCfg `map:"registry"`
}

// registryCfg 是注册中心的配置。缺省时服务端不向任何注册中心登记自己。
type registryCfg struct {
	// Type 是注册中心类型，目前只有 nacos。
	Type string `map:"type"`
	// Servers 是注册中心地址列表。
	Servers []string `map:"servers"`
	// Namespace 是命名空间 ID。
	Namespace string `map:"namespace"`
	// Group 是服务分组，默认 DEFAULT_GROUP。
	Group string `map:"group"`
	// Username 是登录用户名，为空时不登录。
	Username string `map:"username"`
	// Password 是登录密码。
	Password string `map:"password"`
	// IP 是登记用的 IP，为空时从监听地址推导。
	IP string `map:"ip"`
	// HeartbeatInterval 是心跳间隔，单位毫秒，默认 5000。
	HeartbeatInterval uint64 `map:"heartbeat_interval"`
	// Strict 为 true 时登记失败即启动失败，默认 false。
	Strict *bool `map:"strict"`
}

// NewServer 创建一个 gRPC 服务端实例，并从 app.grpc_servers 配置补全同名项。
//
// The exported wrapper NewServer is declared in api.go, which collects the
// public API surface of the package.
func newServer(name string) *Server {
	s := &Server{Name: name, ShutdownTimeout: 10 * time.Second}
	s.applyConfig()
	return s
}

// ServersFromConfig 按 app.grpc_servers 配置创建全部 gRPC 服务端实例。
//
// The exported wrapper ServersFromConfig is declared in api.go, which collects
// the public API surface of the package.
func serversFromConfig() []*Server {
	cfgs, err := def.GetObj[[]serverCfg]("app.grpc_servers")
	if err != nil {
		return nil
	}
	servers := make([]*Server, 0, len(cfgs))
	for _, c := range cfgs {
		if c.Name == "" {
			log.Panic("The gRPC server name must not be empty! Please check the configuration files.")
		}
		servers = append(servers, newServer(c.Name))
	}
	return servers
}

// applyConfig 用配置里的同名项补全该服务端。
func (s *Server) applyConfig() {
	cfgs, err := def.GetObj[[]serverCfg]("app.grpc_servers")
	if err != nil {
		return
	}
	for _, scfg := range cfgs {
		if scfg.Name != s.Name {
			continue
		}
		if scfg.Port > 0 {
			s.Port = scfg.Port
		}
		if scfg.CertFile != "" {
			s.CertFile = scfg.CertFile
		}
		if scfg.KeyFile != "" {
			s.KeyFile = scfg.KeyFile
		}
		if scfg.Debug != nil {
			s.Debug = *scfg.Debug
		}
		if scfg.ShutdownTimeout > 0 {
			s.ShutdownTimeout = time.Millisecond * time.Duration(scfg.ShutdownTimeout)
		}
		// 登记相关的字段是「代码覆盖配置」，与上面的端口等字段「配置覆盖代码」相反。
		// 这是设计规格第 5.4 节的约定：登记行为的决策方是应用代码，
		// 代码里显式设置过的字段不被配置覆盖。
		if scfg.Registry != nil && s.Registry == nil {
			reg, err := newRegistryFromConfig(*scfg.Registry)
			if err != nil {
				// 注册中心配置有问题不该让整个应用起不来：只告警，服务照常启动。
				s.warnRegistryConfig(err)
			} else {
				s.Registry = reg
			}
		}
		if scfg.Registry != nil && scfg.Registry.IP != "" && s.RegistryIP == "" {
			s.RegistryIP = scfg.Registry.IP
		}
		if scfg.Registry != nil && scfg.Registry.Strict != nil && !s.RegistryStrict {
			s.RegistryStrict = *scfg.Registry.Strict
		}
	}
}

// warnRegistryConfig 报告注册中心配置不合法的情况。
//
// newServer 与 Start 各读一次配置，同一份非法配置会被读到两次，
// 因此只告警一次：第一次告警，之后降级为调试日志，免得输出两条一模一样的告警。
// 只有真正告警过才记下这个状态：第一次读配置时配置还没加载到位的话，
// 那一次根本没有告警（注册中心仍然是 nil），Start() 时读到非法配置仍要正常告警。
func (s *Server) warnRegistryConfig(err error) {
	s.mu.Lock()
	warned := s.registryWarned
	s.registryWarned = true
	s.mu.Unlock()
	if warned {
		log.DebugErrF("Cannot create the registry of the gRPC server [{0}]", err, s.Name)
		return
	}
	log.WarnErrF("Cannot create the registry of the gRPC server [{0}]", err, s.Name)
}

// newRegistryFromConfig 按配置创建注册中心。
func newRegistryFromConfig(cfg registryCfg) (Registry, error) {
	switch cfg.Type {
	case "", "nacos":
		nacos := NacosConfig{
			Servers:           cfg.Servers,
			Namespace:         cfg.Namespace,
			Group:             cfg.Group,
			Username:          cfg.Username,
			Password:          cfg.Password,
			HeartbeatInterval: time.Duration(cfg.HeartbeatInterval) * time.Millisecond,
		}
		return newNacosRegistry(nacos)
	default:
		return nil, errs.New("The registry type [{0}] is not supported", cfg.Type)
	}
}

// addService 挂载一个服务到该服务端。
func (s *Server) addService(svc *Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.services = append(s.services, svc)
}

// buildGrpcServer 构建 grpc 服务端并注册全部服务。
func (s *Server) buildGrpcServer() (*grpc.Server, error) {
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(unaryInterceptors()...),
		grpc.ChainStreamInterceptor(streamInterceptors()...),
	}
	if s.CertFile != "" && s.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(s.CertFile, s.KeyFile)
		if err != nil {
			return nil, errs.Wrap(err, "Cannot load the TLS key pair of the gRPC server [{0}]", s.Name)
		}
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}})))
	}
	gs := grpc.NewServer(opts...)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, svc := range s.services {
		desc, err := svc.buildServiceDesc()
		if err != nil {
			return nil, errs.Wrap(err, "Cannot build the service descriptor of the gRPC server [{0}]", s.Name)
		}
		gs.RegisterService(desc, struct{}{})
	}
	return gs, nil
}

// serve 在给定的监听器上提供服务，直到服务停止。
func (s *Server) serve(lis net.Listener) {
	gs, err := s.buildGrpcServer()
	if err != nil {
		log.ErrorErrF("Cannot build the gRPC server [{0}]", err, s.Name)
		return
	}
	s.mu.Lock()
	s.server = gs
	s.mu.Unlock()
	if err := gs.Serve(lis); err != nil {
		log.ErrorErrF("The gRPC server [{0}] stopped with an error", err, s.Name)
	}
}

// registerInstances 登记全部已挂载的服务。登记按 gRPC 服务名进行，与客户端的
// 默认查找名一致，因此客户端无需任何额外配置即可发现本服务端。
func (s *Server) registerInstances(ctx context.Context, addr string, port uint16) error {
	if s.Registry == nil {
		return nil
	}
	s.mu.Lock()
	svcs := make([]*Service, len(s.services))
	copy(svcs, s.services)
	s.mu.Unlock()

	instanceAddr := net.JoinHostPort(addr, strconv.Itoa(int(port)))
	registered := make(map[string]Instance, len(svcs))
	for _, svc := range svcs {
		inst := Instance{
			Addr:    instanceAddr,
			Healthy: true,
			Weight:  1.0,
			Metadata: map[string]string{
				"server":  s.Name,
				"service": svc.Name,
			},
		}
		if err := s.Registry.Register(ctx, svc.Name, inst); err != nil {
			// 登记中途失败时，把已经登记的服务注销掉，避免留下没人认领的实例。
			s.deregisterRegistered(ctx, registered)
			return errs.Wrap(err, "Cannot register the service [{0}] [{1}] to the registry", svc.Name, inst.Addr)
		}
		// 登记成功后打一条日志，运维从应用日志就能确认登记了哪个服务、
		// 登记到哪个地址，不必反过来查注册中心的控制台。
		log.Info("The service [{0}] of the gRPC server [{1}] is registered to the registry with the address [{2}]",
			svc.Name, s.Name, instanceAddr)
		registered[svc.Name] = inst
	}

	s.mu.Lock()
	stopped := s.stopped
	if !stopped {
		s.registered = registered
	}
	s.mu.Unlock()
	if stopped {
		// 服务端在登记期间已经停了，把刚登记的实例注销掉，
		// 否则它们会留在注册中心里，变成没人认领的僵尸实例。
		log.Info("The gRPC server [{0}] was stopped while registering, the registered instances [{1}] are deregistered", s.Name, instanceAddr)
		s.deregisterRegistered(ctx, registered)
	}
	return nil
}

// deregisterRegistered 注销给定的实例。注销失败只告警——进程即将退出，重试没有意义。
func (s *Server) deregisterRegistered(ctx context.Context, registered map[string]Instance) {
	if s.Registry == nil || len(registered) == 0 {
		return
	}
	for service, inst := range registered {
		if err := s.Registry.Deregister(ctx, service, inst); err != nil {
			log.WarnErrF("Cannot deregister the service [{0}] [{1}] from the registry", err, service, inst.Addr)
		}
	}
}

// registryAddress 推导向注册中心登记的 IP。优先用显式配置，其次用监听地址，
// 监听地址不可用（通配地址或主机名）时探测本机的出站地址。
// 探测失败，或者探测出来的地址同样不可用，都拿不到可登记的地址，
// 直接返回错误，由调用方按失败策略处理。
// 显式配置的 IP 不做可用性校验：规格第 5.2 节规定显式值由用户负责。
func (s *Server) registryAddress(lis net.Listener) (string, error) {
	if s.RegistryIP != "" {
		return s.RegistryIP, nil
	}
	host, _, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		return "", errs.Wrap(err, "Cannot read the listening address [{0}]", lis.Addr())
	}
	if usableRegistryHost(host) {
		return host, nil
	}
	// 监听地址是通配地址或主机名时，客户端拿它连不上服务端，改为探测出站地址。
	// 探测失败就拿不到可登记的地址，只能返回错误，由调用方 Start() 按
	// RegistryStrict 策略处理（非严格模式告警继续，严格模式关掉监听器返回错误）。
	// 这里不退回监听地址：退回去的仍是通配地址或主机名，登记出去客户端连不上。
	outbound, err := s.probeOutboundIP()
	if err != nil {
		return "", errs.Wrap(err, "Cannot detect the outbound address of this host to register the gRPC server [{0}] on the address [{1}]", s.Name, lis.Addr())
	}
	// 探测出来的地址也要过一遍可用性校验：某些路由与接口配置下探测会得到
	// 0.0.0.0 之类的通配地址、空地址或者根本解析不出来的字符串，
	// 那样登记出去客户端根本连不上，而注册中心里还看不出明显的错误值。
	// 这种情况当作拿不到可登记的地址，返回带上下文的错误。
	if !usableProbedRegistryHost(outbound) {
		cause := errs.New("The detected outbound address [{0}] is not a usable address", outbound)
		return "", errs.Wrap(cause, "Cannot detect the outbound address of this host to register the gRPC server [{0}] on the address [{1}]", s.Name, lis.Addr())
	}
	return outbound, nil
}

// probeOutboundIP 探测本机的出站地址。
func (s *Server) probeOutboundIP() (string, error) {
	// 与本文件其余共享字段一致，读取受保护的字段要持锁。
	// 取出函数指针后立刻放锁，探测本身不持锁。
	s.mu.Lock()
	probe := s.outboundIP
	s.mu.Unlock()
	if probe != nil {
		return probe()
	}
	return localOutboundIP()
}

// usableRegistryHost 判断监听地址的主机部分能不能作为登记地址。
// 只有能被解析成合法 IP 的主机部分才可用：通配地址与空地址客户端连不上，
// 主机名不是 IP，登记出去客户端同样用不了，这三种都要走探测出站地址的分支。
func usableRegistryHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && !ip.IsUnspecified()
}

// usableProbedRegistryHost 判断探测出来的出站地址能不能作为登记地址。
//
// 它比 usableRegistryHost 更严：空地址、通配地址与解析不出来的字符串之外，
// 链路本地地址（169.254.0.0/16、fe80::/10）与组播地址同样不可用。
// 链路本地地址不跨链路路由，组播地址不是单播目标，两者登记出去客户端都连不上，
// 表现出来就是「登记成功却静默不可用」。
//
// 回环地址是允许的：客户端与服务端同机时回环地址就是正确的地址，
// 某些隔离的容器里到外网的路由也走回环，拒掉它反而让登记直接失败。
//
// 监听地址分支不用这个更严的判定：设计规格第 5.2 节规定「监听地址的 IP 不是
// 通配地址就直接用它」，绑在链路本地地址上的监听器必须被直接采用，
// 改了共享的判定就会连带违反这条约定。
func usableProbedRegistryHost(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() {
		return false
	}
	return !ip.IsLinkLocalUnicast() && !ip.IsMulticast()
}

// localOutboundIP 探测本机的出站地址。UDP 连接不会真正发送数据，
// 只是让内核按路由表选一个源地址。
func localOutboundIP() (string, error) {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "", errs.Wrap(err, "Cannot detect the outbound address of this host")
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return "", errs.New("The outbound address of this host is not a UDP address")
	}
	return addr.IP.String(), nil
}

// Start 启动该服务端并阻塞，直到服务端停止。
func (s *Server) Start() error {
	// 配置可能在服务端实例创建之后才被加载，因此这里再读一次配置。
	s.applyConfig()

	gs, err := s.buildGrpcServer()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.server = gs
	s.mu.Unlock()

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", s.Port))
	if err != nil {
		return errs.Wrap(err, "Cannot listen on the port [{0}] of the gRPC server [{1}]", s.Port, s.Name)
	}
	s.mu.Lock()
	s.addr = lis.Addr().String()
	port := s.Port
	s.mu.Unlock()
	if addr, ok := lis.Addr().(*net.TCPAddr); ok {
		port = uint16(addr.Port)
		s.mu.Lock()
		s.Port = port
		s.mu.Unlock()
	}

	// 登记要在监听成功之后，因为登记需要真实端口。
	// 没有注册中心时不做登记，行为与接入登记之前完全一致。
	if s.Registry != nil {
		// 先算出登记地址，再登记。两步的错误合并成同一个错误，
		// 统一走一次失败策略：严格模式关掉监听器并返回错误，
		// 非严格模式只告警，服务照常启动。
		registryAddr, err := s.registryAddress(lis)
		if err == nil {
			err = s.registerInstances(context.Background(), registryAddr, port)
		}
		if err != nil {
			if s.RegistryStrict {
				// 严格模式下必须先关掉监听器再返回，否则套接字泄漏、端口被占。
				lis.Close()
				return err
			}
			// 非严格模式下只告警，监听器继续使用，服务照常启动。
			log.WarnErrF("Cannot register the gRPC server [{0}] to the registry", err, s.Name)
		}
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-quit
		ctx, cancel := context.WithTimeout(context.Background(), s.ShutdownTimeout)
		defer cancel()
		s.Stop(ctx)
	}()

	log.Info("The gRPC server [{0}] is started on port: {1}", s.Name, s.Port)
	if err := gs.Serve(lis); err != nil {
		return err
	}
	return nil
}

// Addr 返回服务端实际监听的地址。服务端尚未启动时返回空字符串。
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Stop 优雅停止该服务端。超过优雅停止的等待时长则强制停止。
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	gs := s.server
	// 置位停止标志：Stop 之后才到达的登记会被立即注销，
	// 否则那些实例会留在注册中心里，变成没人认领的僵尸实例。
	s.stopped = true
	registered := s.registered
	s.registered = nil
	s.mu.Unlock()
	if gs == nil {
		return nil
	}
	// 先注销再停止服务，这样注册中心里不会拿到即将失效的实例。
	s.deregisterRegistered(ctx, registered)
	done := make(chan struct{})
	go func() {
		gs.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		gs.Stop()
		return ctx.Err()
	}
}

// Mount 把一个 gRPC 服务挂载到应用中指定的 gRPC 服务端上。
// 与 sprout 的 Mount 语义一致：未指定服务端名时挂到第一个 gRPC 服务端。
//
// The exported wrapper Mount is declared in api.go, which collects the public
// API surface of the package.
func mount[C any](svc *Service, a *sp.App[C], svrName ...string) {
	a.Initializers = append(a.Initializers, func(app *sp.App[C]) error {
		target, err := findServer(app, svc.Name, svrName...)
		if err != nil {
			return err
		}
		target.addService(svc)
		return nil
	})
}

// findServer 在应用的运行组件中查找 gRPC 服务端。
func findServer[C any](app *sp.App[C], serviceName string, svrName ...string) (*Server, error) {
	for _, r := range app.Runners {
		srv, ok := r.(*Server)
		if !ok {
			continue
		}
		if len(svrName) == 0 {
			return srv, nil
		}
		if srv.Name == svrName[0] {
			return srv, nil
		}
	}
	if len(svrName) == 0 {
		return nil, errs.New("Failed to mount the service [{0}]: the application has no gRPC server", serviceName)
	}
	return nil, errs.New("Failed to mount the service to the gRPC server [{0}]: the server is not defined", svrName[0])
}
