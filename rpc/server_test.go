package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"sync"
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
	skipWithoutOutboundAddress(t)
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
	skipWithoutOutboundAddress(t)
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
	skipWithoutOutboundAddress(t)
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

// skipWithoutOutboundAddress 在本机探测不到可用的出站地址时跳过测试。
//
// 服务端监听通配地址时，登记地址靠探测本机出站地址得到。受限网络或 CI
// 环境里探测会失败，登记随之失败，那是环境原因而不是代码的问题，
// 因此跳过而不是让测试失败。
// 只跳过「探测出站地址」这一个原因：登记本身的失败不在此列。
func skipWithoutOutboundAddress(t *testing.T) {
	t.Helper()
	outbound, err := localOutboundIP()
	if err != nil {
		t.Skipf("the outbound address cannot be detected on this host: %v", err)
	}
	if !usableProbedRegistryHost(outbound) {
		t.Skipf("the detected outbound address [%s] is not usable on this host", outbound)
	}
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
	skipWithoutOutboundAddress(t)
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

// TestTheServerDeregistersTheRegisteredServicesWhenTheRegistrationFails 验证登记
// 中途失败时，把已经登记的服务注销掉，注册中心里不会留下没人认领的实例。
// 登记是按服务逐个进行的：第一个成功、第二个失败时，第一个必须被注销。
func TestTheServerDeregistersTheRegisteredServicesWhenTheRegistrationFails(t *testing.T) {
	// 登记失败会打一条告警，测试期间把日志级别调到 ERROR，保持输出干净。
	silenceWarnings(t)
	reg := &fakeRegistry{
		ch: make(chan []Instance, 1),
		registerErrFor: map[string]error{
			"demo.Second": errors.New("the registry refused the second service"),
		},
	}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg, RegistryIP: "10.9.8.7"}
	srv.addService(helloService())
	srv.addService(&Service{
		Name: "demo.Second",
		Methods: []Method{
			unary("Hello", func(ctx *Context, in *svcHelloReq) (*svcHelloResp, error) {
				return &svcHelloResp{Greeting: "hello " + in.Name}, nil
			}),
		},
	})
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	// 第一个服务登记成功，第二个失败，第一个必须被注销。
	waitFor(t, func() bool { return len(reg.deregisteredServiceNames()) == 1 })
	if names := reg.deregisteredServiceNames(); names[0] != "demo.Greeter" {
		t.Errorf("the deregistered service names = %v, want [demo.Greeter]", names)
	}
	// 失败的那个服务没有登记成功，不该出现在注销列表里。
	if names := reg.deregisteredServiceNames(); len(names) != 1 {
		t.Errorf("the deregistered service names = %v, want only the registered one", names)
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
// 测试走生产入口 newServer，配置是被服务端自己读进去的。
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

	// 生产入口：newServer 会按名字匹配配置项并读进去。
	srv := newServer("grpc")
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
// 三个字段都要验：注册中心实例、严格模式、登记 IP，冲突的方向都是「代码赢」。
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
						"strict": false
					}
				}
			]
		}
	}`); err != nil {
		t.Fatalf("set the configuration: %v", err)
	}

	// 生产入口：配置在这一步被读进去。
	srv := newServer("grpc")
	// 代码里显式设置登记字段：配置里的 strict 是 false、ip 是 10.9.8.7，
	// 注册中心也换成代码里的实例，三者都与配置冲突。
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	srv.Registry = reg
	srv.RegistryStrict = true
	srv.RegistryIP = "192.168.1.2"

	// Start() 会再读一次配置，被代码设置过的字段不能被配置覆盖。
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	waitFor(t, func() bool { return srv.Addr() != "" })

	// 代码里设置的注册中心实例不被配置覆盖。
	if srv.Registry != Registry(reg) {
		t.Errorf("the registry is overwritten by the configuration: %v", srv.Registry)
	}
	// 代码里设置的严格模式不被配置覆盖：配置是 false，代码是 true，结果是 true。
	if !srv.RegistryStrict {
		t.Errorf("the registry strict flag is overwritten by the configuration")
	}
	// 代码里设置的登记 IP 不被配置覆盖。
	if srv.RegistryIP != "192.168.1.2" {
		t.Errorf("the registry ip = %q, want 192.168.1.2", srv.RegistryIP)
	}
}

// TestTheNewRegistryFromConfigMapsTheFields 验证配置到注册中心的字段映射，
// 尤其是心跳间隔从毫秒到 time.Duration 的换算。
// 换算写错了（比如写成秒）这条测试会红。
func TestTheNewRegistryFromConfigMapsTheFields(t *testing.T) {
	c, err := cfg.ParseJsonString(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc",
					"registry": {
						"type": "nacos",
						"servers": ["127.0.0.1:8848", "127.0.0.1:8849"],
						"namespace": "my_namespace",
						"group": "MY_GROUP",
						"username": "nacos",
						"password": "secret",
						"heartbeat_interval": 3000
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
	if len(cfgs) != 1 || cfgs[0].Registry == nil {
		t.Fatalf("the registry configuration is missing")
	}
	reg, err := newRegistryFromConfig(*cfgs[0].Registry)
	if err != nil {
		t.Fatalf("newRegistryFromConfig: %v", err)
	}
	nacos, ok := reg.(*nacosRegistry)
	if !ok {
		t.Fatalf("the registry = %T, want *nacosRegistry", reg)
	}
	if len(nacos.cfg.Servers) != 2 || nacos.cfg.Servers[0] != "127.0.0.1:8848" || nacos.cfg.Servers[1] != "127.0.0.1:8849" {
		t.Errorf("the servers = %v", nacos.cfg.Servers)
	}
	if nacos.cfg.Namespace != "my_namespace" {
		t.Errorf("the namespace = %q, want my_namespace", nacos.cfg.Namespace)
	}
	if nacos.cfg.Group != "MY_GROUP" {
		t.Errorf("the group = %q, want MY_GROUP", nacos.cfg.Group)
	}
	if nacos.cfg.Username != "nacos" || nacos.cfg.Password != "secret" {
		t.Errorf("the credentials = %q/%q", nacos.cfg.Username, nacos.cfg.Password)
	}
	// 心跳间隔的配置单位是毫秒，3000 毫秒就是 3 秒。
	if nacos.cfg.HeartbeatInterval != 3*time.Second {
		t.Errorf("the heartbeat interval = %v, want 3s", nacos.cfg.HeartbeatInterval)
	}
}

// TestTheServerDoesNotRegisterWithoutTheRegistryConfiguration 验证配置里没有 registry
// 子节时服务端不向任何注册中心登记自己，并且照常提供服务。
// 这是设计规格第 5.3 节的契约。
func TestTheServerDoesNotRegisterWithoutTheRegistryConfiguration(t *testing.T) {
	// 配置是全局的，先存一份，测试结束后还原，别影响其它测试。
	saved := def.GetCfg()
	t.Cleanup(func() { def.SetDefault(saved) })
	if _, err := def.SetDefaultFromStr(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc"
				}
			]
		}
	}`); err != nil {
		t.Fatalf("set the configuration: %v", err)
	}

	// 生产入口：配置在这一步被读进去。
	srv := newServer("grpc")
	if srv.Registry != nil {
		t.Fatalf("the registry = %v, want nil", srv.Registry)
	}
	srv.addService(helloService())
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	// 没有注册中心不影响服务能力：真的调一次 Hello，确认服务照常提供。
	callHello(t, waitForServerAddr(t, srv), "wxy")
}

// TestTheServerWarnsOnlyOnceAboutTheInvalidRegistry 验证注册中心配置不合法时只告警一次。
// newServer 与 Start 各读一次配置，同一份非法配置不该输出两条一模一样的告警。
func TestTheServerWarnsOnlyOnceAboutTheInvalidRegistry(t *testing.T) {
	// 配置是全局的，先存一份，测试结束后还原，别影响其它测试。
	saved := def.GetCfg()
	t.Cleanup(func() { def.SetDefault(saved) })
	if _, err := def.SetDefaultFromStr(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc",
					"registry": {
						"type": "unknown",
						"servers": ["127.0.0.1:8848"]
					}
				}
			]
		}
	}`); err != nil {
		t.Fatalf("set the configuration: %v", err)
	}

	logs := captureLogs(t)
	srv := newServer("grpc")
	if srv.Registry != nil {
		t.Fatalf("the registry = %v, want nil", srv.Registry)
	}
	// Start() 会再读一次配置，同一份非法配置不该再告警一次。
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	waitFor(t, func() bool { return srv.Addr() != "" })
	if got := strings.Count(logs(), "level=WARN"); got != 1 {
		t.Errorf("the warnings = %d, want 1\n%s", got, logs())
	}
}

// TestTheServerWarnsWhenTheRegistryConfigurationArrivesLate 验证配置在服务端创建之后
// 才加载到位时，Start() 读到非法的注册中心配置仍会告警。
// 创建服务端时配置还没到位，那一次根本没有告警，去重逻辑不能把它吃掉。
func TestTheServerWarnsWhenTheRegistryConfigurationArrivesLate(t *testing.T) {
	// 配置是全局的，先存一份，测试结束后还原，别影响其它测试。
	saved := def.GetCfg()
	t.Cleanup(func() { def.SetDefault(saved) })
	// 创建服务端时配置还没加载到位：清空配置，服务端读不到任何配置项。
	def.Clear()
	srv := newServer("grpc")
	if srv.Registry != nil {
		t.Fatalf("the registry = %v, want nil", srv.Registry)
	}
	// 配置这时才加载到位，而且是非法的注册中心配置。
	if _, err := def.SetDefaultFromStr(`{
		"app": {
			"grpc_servers": [
				{
					"name": "grpc",
					"registry": {
						"type": "unknown",
						"servers": ["127.0.0.1:8848"]
					}
				}
			]
		}
	}`); err != nil {
		t.Fatalf("set the configuration: %v", err)
	}

	logs := captureLogs(t)
	// Start() 里再读一次配置，这时才读到非法的注册中心配置，必须告警。
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	waitFor(t, func() bool { return srv.Addr() != "" })
	if got := strings.Count(logs(), "level=WARN"); got != 1 {
		t.Errorf("the warnings = %d, want 1\n%s", got, logs())
	}
}

// syncBuffer 是一个并发安全的缓冲区，用来捕获测试期间的日志。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write 把数据写进缓冲区。
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String 返回缓冲区里的内容。
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs 捕获测试期间的日志，返回读取捕获内容的函数。
// 捕获期间日志不再打到标准输出，测试输出保持干净。
func captureLogs(t *testing.T) func() string {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Logger()
	log.SetLogger(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { log.SetLogger(prev) })
	return buf.String
}
