package rpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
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

// fakeRegistry 是一个可控的注册中心。
type fakeRegistry struct {
	// ch 是实例列表的更新通道。
	ch chan []Instance
	// mu 保护下面的状态。服务端在后台 goroutine 里登记，测试在另一个
	// goroutine 里读取，因此需要加锁，否则 -race 会报竞态。
	mu sync.Mutex
	// registered 是已登记的实例。
	registered []Instance
	// deregistered 是已注销的实例。
	deregistered []Instance
	// registerErr 是登记时返回的错误。
	registerErr error
}

// Discover 返回实例列表的更新通道。
func (r *fakeRegistry) Discover(ctx context.Context, service string) (<-chan []Instance, error) {
	return r.ch, nil
}

// Register 记录一次登记。
func (r *fakeRegistry) Register(ctx context.Context, service string, instance Instance) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.registerErr != nil {
		return r.registerErr
	}
	r.registered = append(r.registered, instance)
	return nil
}

// Deregister 记录一次注销。
func (r *fakeRegistry) Deregister(ctx context.Context, service string, instance Instance) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deregistered = append(r.deregistered, instance)
	return nil
}

// registeredInstances 返回已登记的实例。
func (r *fakeRegistry) registeredInstances() []Instance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Instance(nil), r.registered...)
}

// deregisteredInstances 返回已注销的实例。
func (r *fakeRegistry) deregisteredInstances() []Instance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Instance(nil), r.deregistered...)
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
	beats := make(chan string, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/nacos/v1/ns/instance", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/nacos/v1/ns/instance/beat", func(w http.ResponseWriter, r *http.Request) {
		beats <- r.URL.Query().Get("serviceName")
		w.Write([]byte("ok"))
	})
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
