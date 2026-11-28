package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxy365/basal/cfg"
	"github.com/wxy365/basal/cfg/def"
	"github.com/wxy365/basal/errs"
	"github.com/wxy365/basal/log"
	sp "github.com/wxy365/sprout"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// startTestServer 启动一个只监听本机的 gRPC 服务端，返回监听地址。
func startTestServer(t *testing.T, svc *Service) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second}
	srv.addService(svc)
	go srv.serve(lis)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	return lis.Addr().String()
}

// helloService 返回一个演示一元方法的服务。
func helloService() *Service {
	return &Service{
		Name: "demo.Greeter",
		Methods: []Method{
			unary("Hello", func(ctx *Context, in *svcHelloReq) (*svcHelloResp, error) {
				return &svcHelloResp{Greeting: "hello " + in.Name}, nil
			}),
		},
	}
}

func TestServerServesTheMountedService(t *testing.T) {
	addr := startTestServer(t, helloService())

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	_, msgs, err := buildFileDescriptor("demo", "demo/greeter.proto", []reflect.Type{reflect.TypeOf(svcHelloReq{}), reflect.TypeOf(svcHelloResp{})})
	if err != nil {
		t.Fatalf("buildFileDescriptor: %v", err)
	}
	in := newDynamicMessage(msgs["demo.svcHelloReq"])
	if err := toMessage(reflect.ValueOf(svcHelloReq{Name: "wxy"}), in); err != nil {
		t.Fatalf("toMessage: %v", err)
	}
	out := newDynamicMessage(msgs["demo.svcHelloResp"])
	if err := conn.Invoke(context.Background(), "/demo.Greeter/Hello", in, out); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	var resp svcHelloResp
	if err := fromMessage(out, reflect.ValueOf(&resp).Elem()); err != nil {
		t.Fatalf("fromMessage: %v", err)
	}
	if resp.Greeting != "hello wxy" {
		t.Errorf("the greeting = %q", resp.Greeting)
	}
}

func TestServerReportsTheHandlerError(t *testing.T) {
	svc := &Service{
		Name: "demo.Greeter",
		Methods: []Method{
			unary("Hello", func(ctx *Context, in *svcHelloReq) (*svcHelloResp, error) {
				return nil, errs.New("the name is required").WithCode("guest.name.required").WithStatus(400)
			}),
		},
	}
	addr := startTestServer(t, svc)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	_, msgs, err := buildFileDescriptor("demo", "demo/greeter.proto", []reflect.Type{reflect.TypeOf(svcHelloReq{}), reflect.TypeOf(svcHelloResp{})})
	if err != nil {
		t.Fatalf("buildFileDescriptor: %v", err)
	}
	in := newDynamicMessage(msgs["demo.svcHelloReq"])
	out := newDynamicMessage(msgs["demo.svcHelloResp"])
	err = conn.Invoke(context.Background(), "/demo.Greeter/Hello", in, out)
	if err == nil {
		t.Fatalf("the handler error should be reported to the caller")
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("the error is not a gRPC status: %v", err)
	}
	if st.Code() != codes.InvalidArgument {
		t.Errorf("the code = %s, want %s", st.Code(), codes.InvalidArgument)
	}
	if st.Message() != "the name is required" {
		t.Errorf("the message = %q", st.Message())
	}
}

func TestServerValidatesTheInput(t *testing.T) {
	type validatedReq struct {
		Name string `pb:"1" validate:"required"`
	}
	type validatedResp struct {
		Ok bool `pb:"1"`
	}
	svc := &Service{
		Name: "demo.Validated",
		Methods: []Method{
			unary("Hello", func(ctx *Context, in *validatedReq) (*validatedResp, error) {
				return &validatedResp{Ok: true}, nil
			}),
		},
	}
	addr := startTestServer(t, svc)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	_, msgs, err := buildFileDescriptor("demo", "demo/validated.proto", []reflect.Type{reflect.TypeOf(validatedReq{}), reflect.TypeOf(validatedResp{})})
	if err != nil {
		t.Fatalf("buildFileDescriptor: %v", err)
	}
	in := newDynamicMessage(msgs["demo.validatedReq"])
	out := newDynamicMessage(msgs["demo.validatedResp"])
	err = conn.Invoke(context.Background(), "/demo.Validated/Hello", in, out)
	if err == nil {
		t.Fatalf("the invalid input should be rejected")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.InvalidArgument {
		t.Errorf("the code = %s, want %s", st.Code(), codes.InvalidArgument)
	}
}

func TestMountFindsTheServerByName(t *testing.T) {
	app := &sp.App[struct{}]{}
	srv := &Server{Name: "grpc"}
	app.Runners = append(app.Runners, srv)

	mount(helloService(), app, "grpc")
	if len(app.Initializers) != 1 {
		t.Fatalf("the initializers = %d, want 1", len(app.Initializers))
	}
	if err := app.Initializers[0](app); err != nil {
		t.Fatalf("the initializer: %v", err)
	}
	if len(srv.services) != 1 {
		t.Errorf("the mounted services = %d, want 1", len(srv.services))
	}
}

func TestMountReportsTheMissingServer(t *testing.T) {
	app := &sp.App[struct{}]{}
	mount(helloService(), app, "missing")
	err := app.Initializers[0](app)
	if err == nil {
		t.Fatalf("mounting to a missing server should fail")
	}
}

// TestTheServerRegistersTheMountedServices 验证服务端启动时登记已挂载的服务。
func TestTheServerRegistersTheMountedServices(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg}
	srv.addService(helloService())
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	waitFor(t, func() bool { return len(reg.registeredInstances()) == 1 })
	addr := reg.registeredInstances()[0].Addr
	if addr == "" {
		t.Fatalf("the registered address is empty")
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("the registered address [%s] is invalid: %v", addr, err)
	}
	if port == "0" {
		t.Errorf("the registered port is not the real one")
	}
	// 登记按 gRPC 服务名进行，与客户端的默认查找名一致，客户端才能发现本服务端。
	if names := reg.registeredServiceNames(); len(names) != 1 || names[0] != "demo.Greeter" {
		t.Errorf("the registered service names = %v, want [demo.Greeter]", names)
	}
	if got := reg.registeredInstances()[0].Metadata["service"]; got != "demo.Greeter" {
		t.Errorf("the registered metadata service = %q, want demo.Greeter", got)
	}
}

// TestTheServerDeregistersOnStop 验证服务端停止时注销已登记的实例。
func TestTheServerDeregistersOnStop(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg}
	srv.addService(helloService())
	go srv.Start()
	waitFor(t, func() bool { return len(reg.registeredInstances()) == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Stop(ctx)
	if len(reg.deregisteredInstances()) != 1 {
		t.Errorf("the deregistered services = %d, want 1", len(reg.deregisteredInstances()))
	}
	// 注销用的键与登记用的键一致。
	if names := reg.deregisteredServiceNames(); len(names) != 1 || names[0] != "demo.Greeter" {
		t.Errorf("the deregistered service names = %v, want [demo.Greeter]", names)
	}
}

// TestTheServerFailsToStartWhenTheRegistrationFails 验证严格模式下登记失败会阻止启动。
func TestTheServerFailsToStartWhenTheRegistrationFails(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1), registerErr: errors.New("the registry is down")}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg, RegistryStrict: true}
	srv.addService(helloService())
	err := srv.Start()
	if err == nil {
		t.Fatalf("the start should fail when the registration fails")
	}
	var e *errs.Err
	if !errors.As(err, &e) {
		t.Errorf("the error should be classified as an *errs.Err: %v", err)
	}
	// 严格模式下监听器必须被关闭，否则端口一直被占住。
	port := srv.Port
	if port == 0 {
		t.Fatalf("the server did not record the real port")
	}
	lis, lerr := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if lerr != nil {
		t.Fatalf("the listening socket leaked on the port [%d]: %v", port, lerr)
	}
	lis.Close()
}

// TestTheServerStartsWhenTheRegistrationFails 验证非严格模式下登记失败只告警，
// 服务端照常启动并提供服务。
func TestTheServerStartsWhenTheRegistrationFails(t *testing.T) {
	// 登记失败会打一条告警，测试期间把日志级别调到 ERROR，保持输出干净。
	silenceWarnings(t)
	reg := &fakeRegistry{ch: make(chan []Instance, 1), registerErr: errors.New("the registry is down")}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg}
	srv.addService(helloService())
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	// 登记失败不能影响服务能力：真的调一次 Hello，确认服务照常提供。
	callHello(t, waitForServerAddr(t, srv), "wxy")
}

// waitFor 等待条件成立，超时则让测试失败。
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the condition was not met in time")
}

// waitForServerAddr 等待服务端开始监听，返回本机可直接访问的地址。
func waitForServerAddr(t *testing.T, srv *Server) string {
	t.Helper()
	var addr string
	waitFor(t, func() bool {
		addr = srv.Addr()
		return addr != ""
	})
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("the listening address [%s] is invalid: %v", addr, err)
	}
	return net.JoinHostPort("127.0.0.1", port)
}

// callHello 调用服务端上的 Hello 方法，确认服务真的在提供服务。
func callHello(t *testing.T, addr, name string) {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	_, msgs, err := buildFileDescriptor("demo", "demo/greeter.proto", []reflect.Type{reflect.TypeOf(svcHelloReq{}), reflect.TypeOf(svcHelloResp{})})
	if err != nil {
		t.Fatalf("buildFileDescriptor: %v", err)
	}
	in := newDynamicMessage(msgs["demo.svcHelloReq"])
	if err := toMessage(reflect.ValueOf(svcHelloReq{Name: name}), in); err != nil {
		t.Fatalf("toMessage: %v", err)
	}
	out := newDynamicMessage(msgs["demo.svcHelloResp"])
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 等到服务端真正开始服务再返回，避免与服务启动的时序竞争。
	if err := conn.Invoke(ctx, "/demo.Greeter/Hello", in, out, grpc.WaitForReady(true)); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	var resp svcHelloResp
	if err := fromMessage(out, reflect.ValueOf(&resp).Elem()); err != nil {
		t.Fatalf("fromMessage: %v", err)
	}
	if resp.Greeting != "hello "+name {
		t.Errorf("the greeting = %q", resp.Greeting)
	}
}

// silenceWarnings 把日志级别调到 ERROR，测试结束后恢复，避免测试输出被告警污染。
func silenceWarnings(t *testing.T) {
	t.Helper()
	level := log.Level()
	log.SetLevel(slog.LevelError)
	t.Cleanup(func() {
		log.SetLevel(level)
	})
}

// TestTheServerStartsWhenTheAddressDerivationFails 验证非严格模式下地址推导失败
// 只告警，服务端照常启动并提供服务。
func TestTheServerStartsWhenTheAddressDerivationFails(t *testing.T) {
	// 地址推导失败会打一条告警，测试期间把日志级别调到 ERROR，保持输出干净。
	silenceWarnings(t)
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg}
	srv.outboundIP = func() (string, error) {
		return "", errors.New("there is no outbound route")
	}
	srv.addService(helloService())
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	// 地址拿不到不应该影响服务能力：真的调一次 Hello，确认服务照常提供。
	callHello(t, waitForServerAddr(t, srv), "wxy")
	if got := len(reg.registeredInstances()); got != 0 {
		t.Errorf("the registered instances = %d, want 0", got)
	}
}

// TestTheServerFailsToStartWhenTheAddressDerivationFails 验证严格模式下地址推导失败
// 会关闭监听器并返回错误。
func TestTheServerFailsToStartWhenTheAddressDerivationFails(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg, RegistryStrict: true}
	srv.outboundIP = func() (string, error) {
		return "", errors.New("there is no outbound route")
	}
	srv.addService(helloService())
	err := srv.Start()
	if err == nil {
		t.Fatalf("the start should fail when the address cannot be derived")
	}
	var e *errs.Err
	if !errors.As(err, &e) {
		t.Errorf("the error should be classified as an *errs.Err: %v", err)
	}
	// 严格模式下监听器必须被关闭，否则端口一直被占住。
	port := srv.Port
	if port == 0 {
		t.Fatalf("the server did not record the real port")
	}
	lis, lerr := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if lerr != nil {
		t.Fatalf("the listening socket leaked on the port [%d]: %v", port, lerr)
	}
	lis.Close()
}

// TestTheServerDoesNotProbeTheOutboundAddressWithoutARegistry 验证没有注册中心时
// Start() 不做任何出站探测，行为与接入登记之前完全一致。
func TestTheServerDoesNotProbeTheOutboundAddressWithoutARegistry(t *testing.T) {
	var probes int32
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second}
	// 探测一旦发生就会失败。没有注册中心时不能因此让服务端起不来。
	srv.outboundIP = func() (string, error) {
		atomic.AddInt32(&probes, 1)
		return "", errors.New("there is no outbound route")
	}
	srv.addService(helloService())
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	callHello(t, waitForServerAddr(t, srv), "wxy")
	if got := atomic.LoadInt32(&probes); got != 0 {
		t.Errorf("the outbound address was probed %d times, want 0", got)
	}
}

// TestTheServerDeregistersTheInstancesStoppedWhileRegistering 验证在登记进行中停止
// 服务端时，刚登记的实例也会被注销，不会留在注册中心里变成僵尸实例。
func TestTheServerDeregistersTheInstancesStoppedWhileRegistering(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	// 把登记卡住，好让服务端在登记进行中被停掉。
	reg.registerHook = func(service string) {
		close(started)
		<-release
	}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg}
	srv.addService(helloService())
	go srv.Start()

	// 等登记开始，然后在登记进行中停掉服务端。
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Stop(ctx)
	// 放行登记，登记返回时服务端已经停了。
	close(release)

	// 刚登记的实例必须被注销。
	waitFor(t, func() bool { return len(reg.deregisteredInstances()) == 1 })
	if got := len(reg.registeredInstances()); got != 1 {
		t.Errorf("the registered instances = %d, want 1", got)
	}
	// 注销只发生一次，不能重复注销。
	time.Sleep(100 * time.Millisecond)
	if got := len(reg.deregisteredInstances()); got != 1 {
		t.Errorf("the deregistered instances = %d, want 1", got)
	}
	if names := reg.deregisteredServiceNames(); len(names) != 1 || names[0] != "demo.Greeter" {
		t.Errorf("the deregistered service names = %v, want [demo.Greeter]", names)
	}
}

// TestTheServerReadsTheRegistryFromTheConfiguration 验证配置节能解析出注册中心。
func TestTheServerReadsTheRegistryFromTheConfiguration(t *testing.T) {
	c, err := cfg.ParseJsonString(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc",
					"port": 19090,
					"registry": {
						"type": "nacos",
						"servers": ["127.0.0.1:8848"],
						"group": "MY_GROUP",
						"username": "nacos",
						"password": "nacos",
						"ip": "10.9.8.7",
						"heartbeat_interval": 3000,
						"strict": true
					}
				}
			]
		}
	}`)
	if err != nil {
		t.Fatalf("parse the configuration: %v", err)
	}
	cfgs, err := cfg.GetObj[[]serverCfg](c, "app.grpc_servers")
	if err != nil {
		t.Fatalf("GetObj: %v", err)
	}
	if len(cfgs) != 1 {
		t.Fatalf("the servers = %d, want 1", len(cfgs))
	}
	rc := cfgs[0].Registry
	if rc == nil {
		t.Fatalf("the registry configuration is missing")
	}
	if rc.Type != "nacos" {
		t.Errorf("the type = %q", rc.Type)
	}
	if len(rc.Servers) != 1 || rc.Servers[0] != "127.0.0.1:8848" {
		t.Errorf("the servers = %v", rc.Servers)
	}
	if rc.Group != "MY_GROUP" {
		t.Errorf("the group = %q", rc.Group)
	}
	if rc.Username != "nacos" || rc.Password != "nacos" {
		t.Errorf("the credentials = %q/%q", rc.Username, rc.Password)
	}
	if rc.IP != "10.9.8.7" {
		t.Errorf("the ip = %q", rc.IP)
	}
	if rc.HeartbeatInterval != 3000 {
		t.Errorf("the heartbeat interval = %d", rc.HeartbeatInterval)
	}
	if rc.Strict == nil || !*rc.Strict {
		t.Errorf("the strict flag is not set")
	}
}

// TestTheServerAppliesTheRegistryFromTheConfiguration 验证配置里的注册中心真正生效：
// 服务端实例被补全出注册中心、登记 IP 与严格模式。
func TestTheServerAppliesTheRegistryFromTheConfiguration(t *testing.T) {
	// 配置是全局的，先存一份，测试结束后还原，别影响其它测试。
	saved := def.GetCfg()
	t.Cleanup(func() { def.SetDefault(saved) })
	if _, err := def.SetDefaultFromStr(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc",
					"port": 19091,
					"registry": {
						"type": "nacos",
						"servers": ["127.0.0.1:8848"],
						"group": "MY_GROUP",
						"ip": "10.9.8.7",
						"heartbeat_interval": 3000,
						"strict": true
					}
				}
			]
		}
	}`); err != nil {
		t.Fatalf("set the configuration: %v", err)
	}

	srv := &Server{Name: "grpc"}
	srv.applyConfig()
	if srv.Registry == nil {
		t.Fatalf("the registry is not applied")
	}
	if srv.RegistryIP != "10.9.8.7" {
		t.Errorf("the registry ip = %q, want 10.9.8.7", srv.RegistryIP)
	}
	if !srv.RegistryStrict {
		t.Errorf("the registry strict flag is not applied")
	}
}

// TestTheServerKeepsTheRegistrySetByTheCode 验证代码里显式设置过的登记字段不被配置覆盖。
// 登记相关的字段是「代码覆盖配置」，与端口等字段「配置覆盖代码」相反。
func TestTheServerKeepsTheRegistrySetByTheCode(t *testing.T) {
	// 配置是全局的，先存一份，测试结束后还原，别影响其它测试。
	saved := def.GetCfg()
	t.Cleanup(func() { def.SetDefault(saved) })
	if _, err := def.SetDefaultFromStr(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc",
					"registry": {
						"type": "nacos",
						"servers": ["127.0.0.1:8848"],
						"ip": "10.9.8.7",
						"strict": true
					}
				}
			]
		}
	}`); err != nil {
		t.Fatalf("set the configuration: %v", err)
	}

	srv := &Server{Name: "grpc", RegistryIP: "192.168.1.2"}
	srv.applyConfig()
	// 代码里显式设置的登记 IP 不被配置覆盖。
	if srv.RegistryIP != "192.168.1.2" {
		t.Errorf("the registry ip = %q, want 192.168.1.2", srv.RegistryIP)
	}
	// 代码里没有设置的字段仍然由配置补全。
	if srv.Registry == nil {
		t.Errorf("the registry is not applied")
	}
	if !srv.RegistryStrict {
		t.Errorf("the registry strict flag is not applied")
	}
}
