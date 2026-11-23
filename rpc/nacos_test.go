package rpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxy365/basal/errs"
)

// TestNacosRegistryDiscoversTheInstances 用一个模拟的 Nacos 服务验证实例发现。
func TestNacosRegistryDiscoversTheInstances(t *testing.T) {
	hosts := []map[string]any{
		{"ip": "10.0.0.1", "port": 8080, "healthy": true, "enabled": true, "weight": 1.0},
		{"ip": "10.0.0.2", "port": 8080, "healthy": false, "enabled": true, "weight": 1.0},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"accessToken": "tk", "tokenTtl": 18000})
	})
	mux.HandleFunc("/nacos/v1/ns/instance/list", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("serviceName"); got != "demo-greeter" {
			t.Errorf("the serviceName = %q", got)
		}
		if got := r.URL.Query().Get("groupName"); got != "DEFAULT_GROUP" {
			t.Errorf("the groupName = %q", got)
		}
		if got := r.URL.Query().Get("accessToken"); got != "tk" {
			t.Errorf("the accessToken = %q", got)
		}
		json.NewEncoder(w).Encode(map[string]any{"hosts": hosts})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{
		Servers:  []string{srv.URL},
		Group:    "DEFAULT_GROUP",
		Username: "nacos",
		Password: "nacos",
		Interval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := reg.Discover(ctx, "demo-greeter")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	select {
	case list := <-ch:
		if len(list) != 2 {
			t.Fatalf("the instances = %d, want 2", len(list))
		}
		if list[0].Addr != "10.0.0.1:8080" {
			t.Errorf("the address = %q", list[0].Addr)
		}
		if !list[0].Healthy {
			t.Errorf("the first instance should be healthy")
		}
		if list[1].Healthy {
			t.Errorf("the second instance should be unhealthy")
		}
	case <-ctx.Done():
		t.Fatalf("no instance list received")
	}
}

// TestNacosRegistryPushesTheChanges 验证实例集合变化时会被推送。
func TestNacosRegistryPushesTheChanges(t *testing.T) {
	// mu 保护 current。handler 在自己的 goroutine 里读它，测试在另一个
	// goroutine 里写它，因此需要加锁，否则 -race 会报竞态。
	var mu sync.RWMutex
	var current = []map[string]any{
		{"ip": "10.0.0.1", "port": 8080, "healthy": true, "enabled": true, "weight": 1.0},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance/list", func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		hosts := current
		mu.RUnlock()
		json.NewEncoder(w).Encode(map[string]any{"hosts": hosts})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{
		Servers:  []string{srv.URL},
		Interval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := reg.Discover(ctx, "demo-greeter")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	first := <-ch
	if len(first) != 1 {
		t.Fatalf("the instances = %d, want 1", len(first))
	}

	mu.Lock()
	current = []map[string]any{
		{"ip": "10.0.0.1", "port": 8080, "healthy": true, "enabled": true, "weight": 1.0},
		{"ip": "10.0.0.2", "port": 8080, "healthy": true, "enabled": true, "weight": 1.0},
	}
	mu.Unlock()
	select {
	case second := <-ch:
		if len(second) != 2 {
			t.Fatalf("the instances = %d, want 2", len(second))
		}
	case <-ctx.Done():
		t.Fatalf("the change was not pushed")
	}
}

func TestNacosRegistryNeedsAServer(t *testing.T) {
	if _, err := newNacosRegistry(NacosConfig{}); err == nil {
		t.Errorf("a Nacos registry without a server should be rejected")
	}
}

// TestClientResolvesTheAddressesFromTheRegistry 验证客户端通过注册中心寻址。
func TestClientResolvesTheAddressesFromTheRegistry(t *testing.T) {
	addr := startTestServer(t, helloService())

	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	reg.ch <- []Instance{{Addr: addr, Healthy: true}}

	client, err := newClient("demo.Greeter", withRegistry(reg))
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	defer client.Close()

	hello := doer[svcHelloReq, svcHelloResp](client, "Hello")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := hello(ctx, &svcHelloReq{Name: "wxy"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if resp.Greeting != "hello wxy" {
		t.Errorf("the greeting = %q", resp.Greeting)
	}
}

// registration 记录一次登记或注销。登记与注销都用 gRPC 服务名做键，
// 因此这里把服务名一起记下来，测试才能断言登记用的键。
type registration struct {
	// service 是登记或注销用的服务名。
	service string
	// instance 是被登记或注销的实例。
	instance Instance
}

// fakeRegistry 是一个可控的注册中心。
type fakeRegistry struct {
	// ch 是实例列表的更新通道。
	ch chan []Instance
	// mu 保护下面的状态。服务端在后台 goroutine 里登记，测试在另一个
	// goroutine 里读取，因此需要加锁，否则 -race 会报竞态。
	mu sync.Mutex
	// registered 是已登记的实例。
	registered []registration
	// deregistered 是已注销的实例。
	deregistered []registration
	// registerErr 是登记时返回的错误。
	registerErr error
	// registerHook 在登记时被调用，用来把测试的时序固定住。
	registerHook func(service string)
}

// Discover 返回实例列表的更新通道。
func (r *fakeRegistry) Discover(ctx context.Context, service string) (<-chan []Instance, error) {
	return r.ch, nil
}

// Register 记录一次登记。
func (r *fakeRegistry) Register(ctx context.Context, service string, instance Instance) error {
	// 钩子在锁外调用，测试可以在钩子里阻塞登记而不挡住其它访问。
	if r.registerHook != nil {
		r.registerHook(service)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.registerErr != nil {
		return r.registerErr
	}
	r.registered = append(r.registered, registration{service: service, instance: instance})
	return nil
}

// Deregister 记录一次注销。
func (r *fakeRegistry) Deregister(ctx context.Context, service string, instance Instance) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deregistered = append(r.deregistered, registration{service: service, instance: instance})
	return nil
}

// registeredInstances 返回已登记的实例。
func (r *fakeRegistry) registeredInstances() []Instance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return instancesOf(r.registered)
}

// registeredServiceNames 返回已登记的服务名。
func (r *fakeRegistry) registeredServiceNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return servicesOf(r.registered)
}

// deregisteredInstances 返回已注销的实例。
func (r *fakeRegistry) deregisteredInstances() []Instance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return instancesOf(r.deregistered)
}

// deregisteredServiceNames 返回已注销的服务名。
func (r *fakeRegistry) deregisteredServiceNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return servicesOf(r.deregistered)
}

// instancesOf 取出登记记录里的实例。
func instancesOf(list []registration) []Instance {
	instances := make([]Instance, 0, len(list))
	for _, e := range list {
		instances = append(instances, e.instance)
	}
	return instances
}

// servicesOf 取出登记记录里的服务名。
func servicesOf(list []registration) []string {
	services := make([]string, 0, len(list))
	for _, e := range list {
		services = append(services, e.service)
	}
	return services
}

// TestNacosRegistryRegistersTheInstance 验证登记会调用 Nacos 的实例注册接口。
func TestNacosRegistryRegistersTheInstance(t *testing.T) {
	var gotMethod, gotPath, gotService, gotGroup, gotIP, gotPort string
	var gotToken string
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		q := r.URL.Query()
		gotService = q.Get("serviceName")
		gotGroup = q.Get("groupName")
		gotIP = q.Get("ip")
		gotPort = q.Get("port")
		gotToken = q.Get("accessToken")
		w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{Servers: []string{srv.URL}, Group: "DEFAULT_GROUP"})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := reg.Register(ctx, "demo.Greeter", Instance{Addr: "10.0.0.9:9090"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Deregister(ctx, "demo.Greeter", Instance{Addr: "10.0.0.9:9090"})

	if gotMethod != http.MethodPost {
		t.Errorf("the method = %q, want POST", gotMethod)
	}
	if gotPath != "/nacos/v1/ns/instance" {
		t.Errorf("the path = %q", gotPath)
	}
	if gotService != "demo.Greeter" {
		t.Errorf("the serviceName = %q", gotService)
	}
	if gotGroup != "DEFAULT_GROUP" {
		t.Errorf("the groupName = %q", gotGroup)
	}
	if gotIP != "10.0.0.9" {
		t.Errorf("the ip = %q", gotIP)
	}
	if gotPort != "9090" {
		t.Errorf("the port = %q", gotPort)
	}
	if gotToken != "" {
		t.Errorf("the accessToken = %q, want empty without a username", gotToken)
	}
}

// TestNacosRegistryDeregistersTheInstance 验证注销会调用 Nacos 的实例注销接口。
func TestNacosRegistryDeregistersTheInstance(t *testing.T) {
	var gotMethod string
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{Servers: []string{srv.URL}})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inst := Instance{Addr: "10.0.0.9:9090"}
	if err := reg.Register(ctx, "demo.Greeter", inst); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.Deregister(ctx, "demo.Greeter", inst); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if gotMethod != http.MethodDelete {
		t.Errorf("the method = %q, want DELETE", gotMethod)
	}
}

// TestNacosRegistryKeepsTheInstanceAlive 验证登记后会自动发送心跳。
func TestNacosRegistryKeepsTheInstanceAlive(t *testing.T) {
	beats := make(chan string, 8)
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/nacos/v1/ns/instance/beat", nacosBeatHandler(func(r *http.Request) {
		if r.Method != http.MethodPut {
			return
		}
		// 非阻塞发送，避免测试消费不及时时 handler 阻塞，导致 srv.Close() 一直等待。
		select {
		case beats <- r.URL.Query().Get("serviceName"):
		default:
		}
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{
		Servers:           []string{srv.URL},
		HeartbeatInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inst := Instance{Addr: "10.0.0.9:9090"}
	if err := reg.Register(ctx, "demo.Greeter", inst); err != nil {
		t.Fatalf("Register: %v", err)
	}
	select {
	case got := <-beats:
		if got != "demo.Greeter" {
			t.Errorf("the heart beat serviceName = %q", got)
		}
	case <-ctx.Done():
		t.Fatalf("no heart beat received")
	}
	reg.Deregister(ctx, "demo.Greeter", inst)
}

// TestNacosRegistryBeatsWithPut 验证心跳用 PUT 发出。
// Nacos 的心跳接口只暴露 PUT，用 POST 打过去会得到 501，实例会在心跳超时后被摘除。
func TestNacosRegistryBeatsWithPut(t *testing.T) {
	var mu sync.Mutex
	var gotMethod string
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/nacos/v1/ns/instance/beat", nacosBeatHandler(func(r *http.Request) {
		mu.Lock()
		gotMethod = r.Method
		mu.Unlock()
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{
		Servers:           []string{srv.URL},
		HeartbeatInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inst := Instance{Addr: "10.0.0.9:9090"}
	if err := reg.Register(ctx, "demo.Greeter", inst); err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Deregister(ctx, "demo.Greeter", inst)

	// 等到第一个心跳到达。
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		method := gotMethod
		mu.Unlock()
		if method != "" {
			if method != http.MethodPut {
				t.Errorf("the heart beat method = %q, want %q", method, http.MethodPut)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no heart beat received")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNacosRegistryTellsTheInstancesApart 验证同一服务名的多个实例互不干扰。
func TestNacosRegistryTellsTheInstancesApart(t *testing.T) {
	rec := &instanceRecorder{deleted: map[string]int{}, beats: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			q := r.URL.Query()
			rec.addDeleted(q.Get("ip") + ":" + q.Get("port"))
		}
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/nacos/v1/ns/instance/beat", nacosBeatHandler(func(r *http.Request) {
		if r.Method != http.MethodPut {
			return
		}
		q := r.URL.Query()
		rec.addBeat(q.Get("ip") + ":" + q.Get("port"))
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{
		Servers:           []string{srv.URL},
		HeartbeatInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first := Instance{Addr: "10.0.0.9:9090"}
	second := Instance{Addr: "10.0.0.10:9091"}
	if err := reg.Register(ctx, "demo.Greeter", first); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.Register(ctx, "demo.Greeter", second); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if !rec.waitBeats([]string{first.Addr, second.Addr}, 5*time.Second) {
		t.Fatalf("the instances did not send the heart beat")
	}

	// 注销第一个实例，第二个实例不受影响。
	if err := reg.Deregister(ctx, "demo.Greeter", first); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if got := rec.deletedCount(first.Addr); got != 1 {
		t.Errorf("the deleted count of [%s] = %d, want 1", first.Addr, got)
	}
	if got := rec.deletedCount(second.Addr); got != 0 {
		t.Errorf("the deleted count of [%s] = %d, want 0", second.Addr, got)
	}

	// 留出在途心跳的时间再取基线，然后确认注销的实例不再心跳，另一个实例继续心跳。
	time.Sleep(200 * time.Millisecond)
	base := rec.beatCount(first.Addr)
	baseSecond := rec.beatCount(second.Addr)
	time.Sleep(500 * time.Millisecond)
	if got := rec.beatCount(first.Addr); got != base {
		t.Errorf("the deregistered instance still beats: %d -> %d", base, got)
	}
	if got := rec.beatCount(second.Addr); got <= baseSecond {
		t.Errorf("the remaining instance stopped beating: %d -> %d", baseSecond, got)
	}

	// 停掉剩下实例的心跳，避免关闭测试服务器时产生噪音日志。
	reg.Deregister(ctx, "demo.Greeter", second)
	time.Sleep(100 * time.Millisecond)
}

// TestNacosRegistrySendsTheMetadata 验证登记请求带上了实例元数据，且格式能被 Nacos 接受。
func TestNacosRegistrySendsTheMetadata(t *testing.T) {
	var gotMetadata string
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		gotMetadata = r.URL.Query().Get("metadata")
		w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg, err := newNacosRegistry(NacosConfig{Servers: []string{srv.URL}})
	if err != nil {
		t.Fatalf("newNacosRegistry: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	meta := map[string]string{"server": "grpc", "service": "demo.Greeter"}
	if err := reg.Register(ctx, "demo.Greeter", Instance{Addr: "10.0.0.9:9090", Metadata: meta}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer reg.Deregister(ctx, "demo.Greeter", Instance{Addr: "10.0.0.9:9090"})

	if gotMetadata == "" {
		t.Fatalf("the metadata is not sent")
	}
	// 用 Nacos 服务端的解析规则校验发出去的格式。
	got, err := parseNacosMetadata(gotMetadata)
	if err != nil {
		t.Fatalf("the metadata is not acceptable by Nacos: %v", err)
	}
	if len(got) != len(meta) {
		t.Fatalf("the metadata = %v, want %v", got, meta)
	}
	for k, v := range meta {
		if got[k] != v {
			t.Errorf("the metadata [%s] = %q, want %q", k, got[k], v)
		}
	}
}

// nacosBeatHandler 返回模拟 Nacos 心跳接口的 handler。
// Nacos 只暴露 PUT /nacos/v1/ns/instance/beat，其它方法一律返回 501，
// 状态码与响应体都与真实 Nacos 一致。这样心跳的方法一旦用错，mock 不会把它掩盖掉。
// onBeat 会被每一个心跳请求调用，用来记录方法与参数。
func nacosBeatHandler(onBeat func(r *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if onBeat != nil {
			onBeat(r)
		}
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusNotImplemented)
			w.Write([]byte(`{"status":501,"error":"Not Implemented","message":"no such api:` + r.Method + `:/nacos/v1/ns/instance/beat"}`))
			return
		}
		w.Write([]byte("ok"))
	}
}

// instanceRecorder 记录 Nacos 收到的注销与心跳请求。
type instanceRecorder struct {
	// mu 保护下面的计数。
	mu sync.Mutex
	// deleted 是被注销的实例，键为 "ip:port"。
	deleted map[string]int
	// beats 是各实例的心跳次数，键为 "ip:port"。
	beats map[string]int
}

// deletedCount 返回实例被注销的次数。
func (r *instanceRecorder) deletedCount(addr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deleted[addr]
}

// addDeleted 记录一次注销。
func (r *instanceRecorder) addDeleted(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleted[addr]++
}

// addBeat 记录一次心跳。
func (r *instanceRecorder) addBeat(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beats[addr]++
}

// beatCount 返回实例的心跳次数。
func (r *instanceRecorder) beatCount(addr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.beats[addr]
}

// waitBeats 等待给定的实例都至少发过一次心跳。
func (r *instanceRecorder) waitBeats(addrs []string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		beated := true
		for _, addr := range addrs {
			if r.beatCount(addr) == 0 {
				beated = false
				break
			}
		}
		if beated {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// parseNacosMetadata 复刻 Nacos 服务端 UtilsAndCommons.parseMetadata 的解析规则：
// 先按 JSON 对象解析，解析不了再回退到逗号分隔的 key=value。
// 两种格式都认不出来的，按 Nacos 的行为报错。
func parseNacosMetadata(metadata string) (map[string]string, error) {
	if metadata == "" {
		return map[string]string{}, nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(metadata), &parsed); err == nil && parsed != nil {
		return parsed, nil
	}
	parsed = map[string]string{}
	for _, pair := range strings.Split(metadata, ",") {
		kv := strings.Split(pair, "=")
		if len(kv) != 2 {
			return nil, errs.New("the metadata format is incorrect: [{0}]", metadata)
		}
		parsed[kv[0]] = kv[1]
	}
	return parsed, nil
}
