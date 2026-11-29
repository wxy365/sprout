# sprout/rpc 服务端自动注册 实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让 gRPC 服务端随应用启动时自动把自己登记到注册中心、随应用停止时注销，使 Nacos 场景下的服务端与客户端形成完整闭环。

**Architecture:** `Registry` 接口扩展 `Register`/`Deregister` 两个方法；`Server` 新增 `Registry`、`RegistryStrict`、`RegistryIP` 三个公开字段，在 `Start()` 监听成功后按 gRPC 服务名登记、在 `Stop()` 里注销。Nacos 的登记实现放在 `nacosRegistry` 内部，登记后由它自己维持心跳，注册中心协议不泄漏到 `Server`。

**Tech Stack:** Go 1.26、`google.golang.org/grpc v1.85.0`、`google.golang.org/protobuf v1.36.12`、`github.com/wxy365/basal`（`log` / `errs` / `cfg`）、`net/http/httptest`

## Global Constraints

- **所有 go 命令必须带 `env -u GOROOT` 前缀**：`GOROOT` 指向 Go 1.25 SDK，PATH 里的是 1.27.3，两者不可混用。统一写法：`env -u GOROOT go test ./...`
- **工作目录**：`/Users/wangxiaoyan/Works/git/workspace/sprout`
- **日志**：一律用 `github.com/wxy365/basal/log`。可用函数：`log.Info(format, args...)`、`log.Warn(format, args...)`、`log.WarnErrF(format, err, args...)`、`log.Error(format, args...)`、`log.ErrorErr(err)`、`log.ErrorErrF(format, err, args...)`。`WarnErrF`/`ErrorErrF` 的第一个参数是消息模板，`{0}` 对应 `args` 的第一个元素，错误本身单独传给 slog 的 error 属性。
- **错误**：一律用 `github.com/wxy365/basal/errs`。可用函数：`errs.New(msg, args...) *Err`、`errs.Wrap(cause, msg, args...) *Err`、`(*Err).WithCode(code) *Err`、`(*Err).WithStatus(status) *Err`。
- **注释与文档一律中文**，与 `sprout/rpc` 现有风格一致。
- **提交纪律**：禁止 `git add .` 或 `git add <目录>`，必须逐个文件 `git add`。提交前用 `git diff --cached --stat` 核对暂存区只有本次改动的文件。
- **不改依赖**：不新增任何第三方依赖；`go.mod` 与 `go.sum` 本次不动。
- **测试必须跑在真实 TCP 上**，不得用 mock 传输层代替真实监听。
- **公共 API 汇总**：`rpc/api.go` 是该包公共 API 的汇总处。新增的导出函数都要在那里加薄再导出；类型直接导出，不改名。

---

## File Structure

| 文件 | 职责 |
|---|---|
| `rpc/resolver.go` | 修改：`Registry` 接口增加 `Register` / `Deregister` |
| `rpc/resolver_test.go` | 修改：`Registry` 契约（登记与注销）的测试 |
| `rpc/server.go` | 修改：`Server` 新增三个字段；`Start()` 登记、`Stop()` 注销；`serverCfg` 新增 `registry` 子节；**登记地址推导**（显式 IP → 监听地址 → 出站 IP 探测）实现在本文件，没有新建 `rpc/registry.go` |
| `rpc/server_test.go` | 修改：新增服务端登记生命周期、失败策略、配置节的测试 |
| `rpc/nacos.go` | 修改：`nacosRegistry` 实现 `Register` / `Deregister`、心跳 goroutine、已登记实例状态 |
| `rpc/nacos_test.go` | 修改：`fakeRegistry` 补齐新方法；新增登记、注销、心跳的 HTTP 级测试 |
| `rpc/registry_test.go` | 新建：登记地址推导的测试（被测代码在 `rpc/server.go`） |
| `app.go` | 修改：`App.Run()` 在前台组件返回后有界地等待 runner 结束，让注销能够完成 |
| `app_test.go` | 修改：新增应用退出流程的测试 |
| `docs/superpowers/specs/2026-11-20-sprout-grpc-registry-registration-design.md` | 已存在：设计规格 |

---

### Task 1: 扩展 Registry 接口并补齐既有实现

**Files:**
- Modify: `rpc/resolver.go:29-35`（`Registry` 接口）
- Modify: `rpc/nacos.go`（`nacosRegistry` 增加两个方法）
- Modify: `rpc/nacos_test.go:147-156`（`fakeRegistry`）
- Test: `rpc/resolver_test.go`（新建）

**Interfaces:**
- Consumes: 无（这是链条的第一环）
- Produces:
  ```go
  // Registry 把服务名解析为服务提供者实例列表，并登记本进程提供的实例。
  type Registry interface {
      Discover(ctx context.Context, service string) (<-chan []Instance, error)
      Register(ctx context.Context, service string, instance Instance) error
      Deregister(ctx context.Context, service string, instance Instance) error
  }
  ```
  后续任务依赖 `Instance` 的既有结构（`Addr` 形如 `host:port`、`Healthy`、`Weight`、`Metadata`），登记时用 `Addr` 携带 IP 与端口。

- [ ] **Step 1: 写失败的测试**

新建 `rpc/resolver_test.go`：

```go
package rpc

import (
	"context"
	"testing"
)

// TestTheRegistrySupportsTheRegistration 验证注册中心契约同时覆盖发现与登记。
func TestTheRegistrySupportsTheRegistration(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1)}
	var r Registry = reg
	ctx := context.Background()
	inst := Instance{Addr: "127.0.0.1:9090", Healthy: true}
	if err := r.Register(ctx, "demo.Greeter", inst); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := r.Deregister(ctx, "demo.Greeter", inst); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if len(reg.registeredInstances()) != 1 {
		t.Errorf("the registered instances = %d, want 1", len(reg.registeredInstances()))
	}
	if len(reg.deregisteredInstances()) != 1 {
		t.Errorf("the deregistered instances = %d, want 1", len(reg.deregisteredInstances()))
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run TestTheRegistrySupportsTheRegistration -v`

Expected: 编译失败，报 `reg.Register undefined` 与 `fakeRegistry` 未实现新方法。

- [ ] **Step 3: 扩展 Registry 接口**

修改 `rpc/resolver.go`，把接口替换为：

```go
// Registry 把服务名解析为服务提供者实例列表，并登记本进程提供的实例。
type Registry interface {
	// Discover 订阅指定服务的实例列表，返回实例更新的通道。通道关闭表示订阅结束。
	Discover(ctx context.Context, service string) (<-chan []Instance, error)
	// Register 登记一个服务提供者实例，并维持该实例在注册中心里的存活状态。
	Register(ctx context.Context, service string, instance Instance) error
	// Deregister 注销一个服务提供者实例。
	Deregister(ctx context.Context, service string, instance Instance) error
}
```

- [ ] **Step 4: 补齐 fakeRegistry**

修改 `rpc/nacos_test.go`，把 `fakeRegistry` 替换为：

```go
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
```

`nacos_test.go` 需要新增 `sync` import。

- [ ] **Step 5: 给 nacosRegistry 补上暂不实现的版本，让包恢复编译**

修改 `rpc/nacos.go`，在 `nacosRegistry` 的方法区追加：

```go
// Register 登记一个服务提供者实例。Task 2 会替换成真正的实现。
func (r *nacosRegistry) Register(ctx context.Context, service string, instance Instance) error {
	return errs.New("The Nacos registry does not support the registration yet")
}

// Deregister 注销一个服务提供者实例。Task 2 会替换成真正的实现。
func (r *nacosRegistry) Deregister(ctx context.Context, service string, instance Instance) error {
	return errs.New("The Nacos registry does not support the deregistration yet")
}
```

- [ ] **Step 6: 运行测试确认通过**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -v -run "TestTheRegistrySupportsTheRegistration"`

Expected: PASS。

- [ ] **Step 7: 跑全包测试确认没有破坏既有行为**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./...`

Expected: 全部 ok。

- [ ] **Step 8: 提交**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
git add rpc/resolver.go rpc/nacos.go rpc/nacos_test.go rpc/resolver_test.go
git diff --cached --stat
git commit -m "feat(rpc): extend the registry contract with the registration"
```

---

### Task 2: Nacos 的登记、注销与心跳

**Files:**
- Modify: `rpc/nacos.go`
- Modify: `rpc/nacos_test.go`
- Test: `rpc/nacos_test.go`

**Interfaces:**
- Consumes: Task 1 定义的 `Registry.Register(ctx, service, instance)` / `Registry.Deregister(ctx, service, instance)`；`nacosRegistry` 既有的 `accessToken(ctx)`、`get(ctx, path, q)`、`post(ctx, path, form)`、`baseURL()`。
- Produces:
  ```go
  // NacosConfig 新增字段
  type NacosConfig struct {
      // ... 既有字段 ...
      // HeartbeatInterval 是维持实例存活的心跳间隔，默认 5 秒。
      // 它只作用于服务端登记，客户端不使用该字段。
      HeartbeatInterval time.Duration
  }
  ```
  `nacosRegistry` 内部新增 `registered map[string]*registeredInstance` 与 `mu sync.Mutex`；心跳 goroutine 由 `registeredInstance.cancel` 控制。

- [ ] **Step 1: 写失败的测试**

在 `rpc/nacos_test.go` 末尾追加：

```go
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
		// Nacos 的心跳接口只接受 PUT，用别的方法会返回 501。
		// 这里按方法分发，免得用错方法的缺陷被这个桩悄悄掩盖掉。
		if r.Method != http.MethodPut {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotImplemented)
			w.Write([]byte(`{"status":501,"error":"Not Implemented","message":"no such api:` + r.Method + `:/nacos/v1/ns/instance/beat"}`))
			return
		}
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
```

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run "TestNacosRegistry(Registers|Deregisters|Keeps)" -v`

Expected: FAIL，登记返回 "does not support the registration yet"。

- [ ] **Step 3: 给 NacosConfig 加心跳间隔字段**

修改 `rpc/nacos.go` 的 `NacosConfig`，在 `Interval` 字段之后追加：

```go
	// HeartbeatInterval 是维持实例存活的心跳间隔，默认 5 秒。
	// 它只作用于服务端的登记，客户端不使用该字段。
	HeartbeatInterval time.Duration
```

在 `newNacosRegistry` 里，`cfg.Interval` 的默认值设置之后追加：

```go
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
```

- [ ] **Step 4: 实现登记、注销与心跳**

修改 `rpc/nacos.go`：

第一步，给 `nacosRegistry` 结构体加上状态字段：

```go
type nacosRegistry struct {
	// cfg 是注册中心的配置。
	cfg NacosConfig
	// client 是访问 Nacos 的 HTTP 客户端。
	client *http.Client
	// token 是登录得到的访问令牌。
	token string
	// tokenExpiry 是访问令牌的过期时刻。
	tokenExpiry time.Time
	// mu 保护下面的状态。
	mu sync.Mutex
	// registered 是已登记的实例，键为 "服务名"。
	registered map[string]*registeredInstance
}

// registeredInstance 是一个已登记的实例及其心跳。
type registeredInstance struct {
	// service 是实例所属的服务名。
	service string
	// instance 是实例本身。
	instance Instance
	// cancel 停止该实例的心跳。
	cancel context.CancelFunc
}
```

第二步，在 `newNacosRegistry` 的返回值里加上 `registered: map[string]*registeredInstance{}`。

第三步，把 Task 1 加的两个暂不实现的方法替换成真正的实现：

```go
// Register 登记一个服务提供者实例，并启动维持该实例存活的心跳。
func (r *nacosRegistry) Register(ctx context.Context, service string, instance Instance) error {
	host, port, err := splitInstanceAddr(instance.Addr)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("serviceName", service)
	q.Set("groupName", r.cfg.Group)
	q.Set("ip", host)
	q.Set("port", port)
	q.Set("ephemeral", "true")
	if r.cfg.Namespace != "" {
		q.Set("namespaceId", r.cfg.Namespace)
	}
	if token, err := r.accessToken(ctx); err != nil {
		return err
	} else if token != "" {
		q.Set("accessToken", token)
	}
	body, err := r.request(ctx, http.MethodPost, "/nacos/v1/ns/instance", q)
	if err != nil {
		return err
	}
	if string(body) != "ok" {
		return errs.New("The Nacos registry refused to register the instance [{0}] of the service [{1}]", instance.Addr, service)
	}

	// 登记成功后维持心跳，让注册中心在进程意外退出后自动摘除该实例。
	beatCtx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.registered[service] = &registeredInstance{service: service, instance: instance, cancel: cancel}
	r.mu.Unlock()
	go r.heartbeat(beatCtx, service, instance)
	return nil
}

// Deregister 注销一个服务提供者实例，并停止维持该实例存活的心跳。
func (r *nacosRegistry) Deregister(ctx context.Context, service string, instance Instance) error {
	r.mu.Lock()
	if entry, ok := r.registered[service]; ok {
		entry.cancel()
		delete(r.registered, service)
	}
	r.mu.Unlock()

	host, port, err := splitInstanceAddr(instance.Addr)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("serviceName", service)
	q.Set("groupName", r.cfg.Group)
	q.Set("ip", host)
	q.Set("port", port)
	q.Set("ephemeral", "true")
	if r.cfg.Namespace != "" {
		q.Set("namespaceId", r.cfg.Namespace)
	}
	if token, err := r.accessToken(ctx); err != nil {
		return err
	} else if token != "" {
		q.Set("accessToken", token)
	}
	_, err = r.request(ctx, http.MethodDelete, "/nacos/v1/ns/instance", q)
	return err
}

// heartbeat 定期发送心跳，维持实例在注册中心里的存活状态。
func (r *nacosRegistry) heartbeat(ctx context.Context, service string, instance Instance) {
	host, port, err := splitInstanceAddr(instance.Addr)
	if err != nil {
		log.ErrorErrF("Cannot keep the instance [{0}] of the service [{1}] alive", err, instance.Addr, service)
		return
	}
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.cfg.HeartbeatInterval):
		}
		if err := r.beat(ctx, service, host, port, instance); err != nil {
			failures++
			if failures >= 3 {
				log.ErrorErrF("Cannot keep the instance [{0}] of the service [{1}] alive", err, instance.Addr, service)
			} else {
				log.WarnErrF("Cannot keep the instance [{0}] of the service [{1}] alive", err, instance.Addr, service)
			}
			continue
		}
		failures = 0
	}
}

// beat 发送一次心跳。
func (r *nacosRegistry) beat(ctx context.Context, service, host, port string, instance Instance) error {
	beat := map[string]any{
		"serviceName": service,
		"ip":          host,
		"port":        port,
		"cluster":     "DEFAULT",
		"weight":      1.0,
		"metadata":    instance.Metadata,
		"scheduled":   true,
	}
	raw, err := json.Marshal(beat)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("serviceName", service)
	q.Set("groupName", r.cfg.Group)
	q.Set("ip", host)
	q.Set("port", port)
	q.Set("beat", string(raw))
	if r.cfg.Namespace != "" {
		q.Set("namespaceId", r.cfg.Namespace)
	}
	if token, err := r.accessToken(ctx); err != nil {
		return err
	} else if token != "" {
		q.Set("accessToken", token)
	}
	_, err = r.request(ctx, http.MethodPut, "/nacos/v1/ns/instance/beat", q)
	return err
}

// splitInstanceAddr 把实例地址拆成主机与端口。
func splitInstanceAddr(addr string) (string, string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", errs.Wrap(err, "The instance address [{0}] is invalid", addr)
	}
	return host, port, nil
}
```

**注意**：`Deregister` 与 `Register` 用的是同一个路径，但方法不同，上面的
`request` 辅助函数分别用 `http.MethodDelete` 与 `http.MethodPost`。心跳走的是另一个
路径 `/nacos/v1/ns/instance/beat`，它只接受 `http.MethodPut`——Nacos 对 `POST`
返回 `501`，实例因此不会续约，会被注册中心在心跳超时后摘除。

**注意**：`nacos.go` 需要新增 `encoding/json` 与 `sync` 两个 import；`net` 与 `net/url` 已经在用。

**注意**：现有的 `get` 辅助函数固定用 `GET`，而登记用 `POST`、注销用 `DELETE`。因此必须
新增一个能带方法的辅助函数，并让 `get` 调用它：

```go
// get 发起一次 GET 请求。
func (r *nacosRegistry) get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	return r.request(ctx, http.MethodGet, path, q)
}

// request 发起一次带查询参数的请求。
func (r *nacosRegistry) request(ctx context.Context, method, path string, q url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.baseURL()+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	return r.do(req)
}
```

**注意**：现有 `accessToken` 会并发写 `r.token` 与 `r.tokenExpiry`，与新增的 `r.mu` 冲突。必须把 `accessToken` 的令牌读写也纳入 `r.mu` 保护，否则 `go test -race` 会报竞态。改法：把 `accessToken` 改成：

```go
func (r *nacosRegistry) accessToken(ctx context.Context) (string, error) {
	if r.cfg.Username == "" {
		return "", nil
	}
	r.mu.Lock()
	if r.token != "" && time.Now().Before(r.tokenExpiry) {
		token := r.token
		r.mu.Unlock()
		return token, nil
	}
	r.mu.Unlock()

	form := url.Values{}
	form.Set("username", r.cfg.Username)
	form.Set("password", r.cfg.Password)
	body, err := r.post(ctx, "/nacos/v1/auth/login", form)
	if err != nil {
		return "", err
	}
	var resp struct {
		AccessToken string `json:"accessToken"`
		TokenTTL    int64  `json:"tokenTtl"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", errs.Wrap(err, "Cannot parse the login response of Nacos")
	}
	ttl := resp.TokenTTL
	if ttl <= 0 {
		ttl = 18000
	}
	r.mu.Lock()
	r.token = resp.AccessToken
	// 提前一分钟刷新，避免令牌在请求途中过期。
	r.tokenExpiry = time.Now().Add(time.Duration(ttl-60) * time.Second)
	r.mu.Unlock()
	return resp.AccessToken, nil
}
```

- [ ] **Step 5: 运行测试确认通过**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run "TestNacosRegistry" -v`

Expected: 全部 PASS。

- [ ] **Step 6: 跑竞态检测**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test -race ./rpc/`

Expected: 全部 ok，无 DATA RACE。

- [ ] **Step 7: 跑全包测试**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./...`

Expected: 全部 ok。

- [ ] **Step 8: 提交**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
git add rpc/nacos.go rpc/nacos_test.go
git diff --cached --stat
git commit -m "feat(rpc): register the instances to Nacos and keep them alive"
```

---

### Task 3: 服务端的登记生命周期

**Files:**
- Modify: `rpc/server.go`
- Modify: `rpc/server_test.go`
- Test: `rpc/server_test.go`

**Interfaces:**
- Consumes: Task 1 的 `Registry` 接口；Task 2 的 `Registry.Register` / `Registry.Deregister`；`Server.services`（已挂载的服务列表）、`Server.Port`、`Server.Addr()`。
- Produces:
  ```go
  type Server struct {
      // ... 既有字段 ...
      // Registry 是服务注册中心。为 nil 时该服务端不向注册中心登记自己。
      Registry Registry
      // RegistryStrict 为 true 时，登记失败即启动失败。
      RegistryStrict bool
      // RegistryIP 是向注册中心登记的 IP。为空时从监听地址推导。
      RegistryIP string
      // registered 是已登记的实例，键为 gRPC 服务名。
      registered map[string]Instance
  }
  ```

- [ ] **Step 1: 写失败的测试**

在 `rpc/server_test.go` 末尾追加：

```go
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
}

// TestTheServerFailsToStartWhenTheRegistrationFails 验证严格模式下登记失败会阻止启动。
func TestTheServerFailsToStartWhenTheRegistrationFails(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1), registerErr: errors.New("the registry is down")}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg, RegistryStrict: true}
	srv.addService(helloService())
	if err := srv.Start(); err == nil {
		t.Errorf("the start should fail when the registration fails")
	}
}

// TestTheServerStartsWhenTheRegistrationFails 验证非严格模式下登记失败只告警。
func TestTheServerStartsWhenTheRegistrationFails(t *testing.T) {
	reg := &fakeRegistry{ch: make(chan []Instance, 1), registerErr: errors.New("the registry is down")}
	srv := &Server{Name: "test", ShutdownTimeout: 2 * time.Second, Registry: reg}
	srv.addService(helloService())
	go srv.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	waitFor(t, func() bool { return srv.Addr() != "" })
}
```

两个新的测试辅助函数，放在 `rpc/server_test.go` 里：

```go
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
```

`server_test.go` 需要新增 `errors` 与 `net` 两个 import（`context` 与 `time` 已在用）。

**注意**：这里必须走 `Start()` 而不是内部的 `serve()`——登记逻辑在 `Start()` 里，`serve()` 只负责构建描述符并服务，不做登记。用 `serve()` 的测试根本覆盖不到登记路径。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run "TestTheServer(Registers|Deregisters)" -v`

Expected: FAIL，`Server` 没有 `Registry` 字段。

- [ ] **Step 3: 给 Server 加字段**

修改 `rpc/server.go` 的 `Server` 结构体，在 `ShutdownTimeout` 字段之后追加：

```go
	// Registry 是服务注册中心。为 nil 时该服务端不向注册中心登记自己。
	Registry Registry
	// RegistryStrict 为 true 时，登记失败即启动失败。
	// 默认 false，即登记失败只告警，服务照常启动。
	RegistryStrict bool
	// RegistryIP 是向注册中心登记的 IP。为空时从监听地址推导。
	RegistryIP string
```

在结构体的私有字段区追加：

```go
	// registered 是已登记的实例，键为 gRPC 服务名。
	registered map[string]Instance
```

- [ ] **Step 4: 实现登记与注销**

在 `rpc/server.go` 新增以下方法：

```go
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

	registered := make(map[string]Instance, len(svcs))
	for _, svc := range svcs {
		inst := Instance{
			Addr:    net.JoinHostPort(addr, strconv.Itoa(int(port))),
			Healthy: true,
			Weight:  1.0,
			Metadata: map[string]string{
				"server":  s.Name,
				"service": svc.Name,
			},
		}
		if err := s.Registry.Register(ctx, svc.Name, inst); err != nil {
			// 登记中途失败时，把已经登记的服务注销掉，避免留下没人认领的实例。
			for done, doneInst := range registered {
				if derr := s.Registry.Deregister(ctx, done, doneInst); derr != nil {
					log.WarnErrF("Cannot deregister the service [{0}] from the registry", derr, done)
				}
			}
			return errs.Wrap(err, "Cannot register the service [{0}] to the registry", svc.Name)
		}
		registered[svc.Name] = inst
	}
	s.mu.Lock()
	s.registered = registered
	s.mu.Unlock()
	return nil
}

// deregisterInstances 注销全部已登记的实例。
func (s *Server) deregisterInstances(ctx context.Context) {
	s.mu.Lock()
	registered := s.registered
	s.registered = nil
	s.mu.Unlock()
	if s.Registry == nil {
		return
	}
	for service, inst := range registered {
		if err := s.Registry.Deregister(ctx, service, inst); err != nil {
			log.WarnErrF("Cannot deregister the service [{0}] from the registry", err, service)
		}
	}
}
```

`rpc/server.go` 需要新增 `strconv` import。

- [ ] **Step 5: 把登记接到 Start，把注销接到 Stop**

修改 `Start()`：在 `net.Listen` 成功、`s.addr` 记录之后、`gs.Serve(lis)` 之前插入登记。替换掉原来的这段：

```go
	s.mu.Lock()
	s.addr = lis.Addr().String()
	s.mu.Unlock()
	if addr, ok := lis.Addr().(*net.TCPAddr); ok {
		s.mu.Lock()
		s.Port = uint16(addr.Port)
		s.mu.Unlock()
	}
```

为：

```go
	s.mu.Lock()
	s.addr = lis.Addr().String()
	s.mu.Unlock()
	if addr, ok := lis.Addr().(*net.TCPAddr); ok {
		s.mu.Lock()
		s.Port = uint16(addr.Port)
		s.mu.Unlock()
	}

	// 登记要在监听成功之后，因为登记需要真实端口。
	registryAddr, err := s.registryAddress(lis)
	if err != nil {
		lis.Close()
		return err
	}
	if err := s.registerInstances(context.Background(), registryAddr, s.Port); err != nil {
		lis.Close()
		if s.RegistryStrict {
			return err
		}
		log.WarnErrF("Cannot register the gRPC server [{0}] to the registry", err, s.Name)
	}
```

修改 `Stop()`：在 `if gs == nil { return nil }` 之后、`GracefulStop` 之前插入注销：

```go
	if gs == nil {
		return nil
	}
	s.deregisterInstances(ctx)
```

- [ ] **Step 6: 实现登记地址推导（Task 4 的内容一并落地）**

在 `rpc/server.go` 新增：

```go
// registryAddress 推导向注册中心登记的 IP。优先用显式配置，其次用监听地址，
// 监听地址是通配地址时探测本机的出站地址。
func (s *Server) registryAddress(lis net.Listener) (string, error) {
	if s.RegistryIP != "" {
		return s.RegistryIP, nil
	}
	host, _, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		return "", errs.Wrap(err, "Cannot read the listening address [{0}]", lis.Addr())
	}
	if host != "" && !net.ParseIP(host).IsUnspecified() {
		return host, nil
	}
	outbound, err := localOutboundIP()
	if err != nil {
		return "", err
	}
	return outbound, nil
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
```

**注意**：Task 4 单独验证地址推导，本步骤把实现一并落地，好让 Task 3 的测试能跑通。

- [ ] **Step 7: 运行测试确认通过**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run "TestTheServer(Registers|Deregisters)" -v`

Expected: PASS。

- [ ] **Step 8: 跑全包测试与竞态检测**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test -race ./...`

Expected: 全部 ok。

- [ ] **Step 9: 提交**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
git add rpc/server.go rpc/server_test.go
git diff --cached --stat
git commit -m "feat(rpc): register the gRPC server to the registry with its lifecycle"
```

---

### Task 4: 登记地址推导的独立测试

**Files:**
- Create: `rpc/registry_test.go`
- Modify: `rpc/server.go`（若 Task 3 的实现有偏差则在此修正）

**Interfaces:**
- Consumes: Task 3 的 `(*Server).registryAddress(lis net.Listener) (string, error)` 与 `localOutboundIP() (string, error)`。
- Produces: 无新增导出。

- [ ] **Step 1: 写失败的测试**

新建 `rpc/registry_test.go`：

```go
package rpc

import (
	"net"
	"testing"
)

// lisOf 创建一个只监听本机的监听器。
func lisOf(t *testing.T) net.Listener {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return lis
}

// TestTheRegistryAddressUsesTheExplicitIP 验证显式配置的 IP 优先。
func TestTheRegistryAddressUsesTheExplicitIP(t *testing.T) {
	lis := lisOf(t)
	defer lis.Close()
	srv := &Server{Name: "test", RegistryIP: "10.1.2.3"}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got != "10.1.2.3" {
		t.Errorf("the address = %q, want 10.1.2.3", got)
	}
}

// TestTheRegistryAddressUsesTheListeningAddress 验证监听地址不是通配地址时直接使用。
func TestTheRegistryAddressUsesTheListeningAddress(t *testing.T) {
	lis := lisOf(t)
	defer lis.Close()
	srv := &Server{Name: "test"}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got != "127.0.0.1" {
		t.Errorf("the address = %q, want 127.0.0.1", got)
	}
}

// TestTheRegistryAddressDetectsTheOutboundAddress 验证通配地址时探测出站地址。
func TestTheRegistryAddressDetectsTheOutboundAddress(t *testing.T) {
	lis, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()
	srv := &Server{Name: "test"}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got == "" {
		t.Fatalf("the address is empty")
	}
	if ip := net.ParseIP(got); ip == nil || ip.IsUnspecified() {
		t.Errorf("the address = %q is not a routable address", got)
	}
}
```

- [ ] **Step 2: 运行测试确认通过或失败**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run "TestTheRegistryAddress" -v`

Expected: PASS（实现已在 Task 3 落地）。若失败，按 Task 3 Step 6 的代码修正 `rpc/server.go` 后重跑。

- [ ] **Step 3: 跑全包测试**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./...`

Expected: 全部 ok。

- [ ] **Step 4: 提交**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
git add rpc/registry_test.go rpc/server.go
git diff --cached --stat
git commit -m "test(rpc): cover the derivation of the registration address"
```

---

### Task 5: 注册中心的配置节

**Files:**
- Modify: `rpc/server.go`（`serverCfg` 与 `applyConfig`）
- Test: `rpc/server_test.go`

**Interfaces:**
- Consumes: Task 3 的 `Server.Registry` / `RegistryStrict` / `RegistryIP` 字段；Task 2 的 `newNacosRegistry(cfg NacosConfig) (Registry, error)` 与 `NacosConfig.HeartbeatInterval`。
- Produces:
  ```go
  // serverCfg 是 app.grpc_servers 配置项。
  type serverCfg struct {
      Name            string        `map:"name"`
      Port            uint16        `map:"port"`
      CertFile        string        `map:"cert_file"`
      KeyFile         string        `map:"key_file"`
      Debug           *bool         `map:"debug"`
      ShutdownTimeout uint64        `map:"shutdown_timeout"`
      Registry        *registryCfg  `map:"registry"`
  }

  // registryCfg 是注册中心的配置。
  type registryCfg struct {
      Type              string `map:"type"`
      Servers           []string `map:"servers"`
      Namespace         string `map:"namespace"`
      Group             string `map:"group"`
      Username          string `map:"username"`
      Password          string `map:"password"`
      IP                string `map:"ip"`
      HeartbeatInterval uint64 `map:"heartbeat_interval"`
      Strict            *bool  `map:"strict"`
  }
  ```

- [ ] **Step 1: 写失败的测试**

在 `rpc/server_test.go` 末尾追加：

```go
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
```

`server_test.go` 需要新增 `github.com/wxy365/basal/cfg` 的 import。`cfg.ParseJsonString` 解析 JSON 字符串，
`cfg.GetObj` 按点号路径取出嵌套的值并用 mapstructure 解码——`basal/ds/maps.ToObj` 开着
`WeaklyTypedInput`，所以 JSON 里的数字与字符串数组能分别落到 `uint16`、`uint64` 与 `[]string`。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run TestTheServerReadsTheRegistryFromTheConfiguration -v`

Expected: 编译失败，`serverCfg` 没有 `Registry` 字段。

- [ ] **Step 3: 扩展配置结构**

修改 `rpc/server.go` 的 `serverCfg`：

```go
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
```

- [ ] **Step 4: 在 applyConfig 里填充登记相关的字段**

修改 `applyConfig`，在既有的字段补全之后追加：

```go
		if scfg.Registry != nil && s.Registry == nil {
			reg, err := newRegistryFromConfig(*scfg.Registry)
			if err != nil {
				log.WarnErrF("Cannot create the registry of the gRPC server [{0}]", err, s.Name)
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
```

新增构造函数：

```go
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
```

**注意**：登记相关的字段只在**仍为零值**时才被配置填充——这是设计规格第 5.4 节的约定：代码显式设置过的字段不被配置覆盖。`applyConfig` 现有的端口等字段是配置覆盖代码，两者优先级相反，属于有意为之。

- [ ] **Step 5: 运行测试确认通过**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./rpc/ -run TestTheServerReadsTheRegistryFromTheConfiguration -v`

Expected: PASS。

- [ ] **Step 6: 跑全包测试**

Run: `cd /Users/wangxiaoyan/Works/git/workspace/sprout && env -u GOROOT go test ./...`

Expected: 全部 ok。

- [ ] **Step 7: 提交**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
git add rpc/server.go rpc/server_test.go
git diff --cached --stat
git commit -m "feat(rpc): read the registry of the gRPC server from the configuration"
```

---

### Task 6: 端到端验证与文档

**Files:**
- Modify: `docs/superpowers/specs/2026-11-20-sprout-grpc-registry-registration-design.md`（若实现与规格有出入，回头修订）
- Modify: `../../../CLAUDE.md`（工作区根目录的 CLAUDE.md，补充服务端登记的说明）—— 该文件不在 git 仓库内，单独确认后再改
- Test: 真实 Nacos 端到端

**Interfaces:**
- Consumes: Task 1~5 的全部产出。
- Produces: 无代码产出，产出的是验证结论与文档。

- [ ] **Step 1: 启动真实 Nacos**

本机的 Docker daemon 起不来，用官方发行版 + Corretto JDK 8：

```bash
cd /tmp
curl -sL --max-time 900 -C - -o nacos-server-2.4.3.tar.gz \
  "https://ghproxy.net/https://github.com/alibaba/nacos/releases/download/2.4.3/nacos-server-2.4.3.tar.gz"
tar -xzf nacos-server-2.4.3.tar.gz
export JAVA_HOME=/Users/wangxiaoyan/Library/Java/JavaVirtualMachines/corretto-1.8.0_462/Contents/Home
cd /tmp/nacos && bash bin/startup.sh -m standalone
```

等待就绪（首次启动约 4~5 分钟）：

```bash
for i in $(seq 1 90); do
  code=$(curl -s --max-time 5 -o /dev/null -w "%{http_code}" \
    "http://127.0.0.1:8848/nacos/v1/console/health/readiness" 2>/dev/null)
  [ "$code" = "200" ] && echo "Nacos 就绪" && break
  sleep 5
done
```

- [ ] **Step 2: 让服务端带上注册中心跑起来**

写一个临时验证程序（放在 `mimo` 模块内，因为 `mimo` 不是 git 仓库，不会污染仓库）：

```bash
mkdir -p /Users/wangxiaoyan/Works/git/workspace/mimo/tmpreg
```

`mimo/tmpreg/main.go`：

```go
// Command tmpreg is a temporary verification of the server side registration.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/wxy365/basal/log"
	"github.com/wxy365/sprout"
	sproutrpc "github.com/wxy365/sprout/rpc"
)

type appCtx struct{}

type helloReq struct {
	Name string `pb:"1"`
}

type helloResp struct {
	Greeting string `pb:"1"`
}

func main() {
	srv := sproutrpc.NewServer("grpc")
	srv.Port = 9090
	srv.Registry = sproutrpc.NewNacosRegistry(sproutrpc.NacosConfig{
		Servers: []string{"127.0.0.1:8848"},
		Group:   "DEFAULT_GROUP",
	})
	app := &sprout.App[*appCtx]{Name: "reg-example", Runners: []sprout.Runner{srv}}
	sproutrpc.Mount(&sproutrpc.Service{
		Name: "demo.Greeter",
		Methods: []sproutrpc.Method{
			sproutrpc.Unary("Hello", func(ctx *sproutrpc.Context, in *helloReq) (*helloResp, error) {
				return &helloResp{Greeting: "hello " + in.Name}, nil
			}),
		},
	}, app, "grpc")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		<-ctx.Done()
		srv.Stop(context.Background())
	}()
	log.Info("the registration example is starting")
	app.Run()
	os.Exit(0)
}
```

**注意**：`sproutrpc.NewNacosRegistry` 返回 `(Registry, error)`，赋值时需要处理错误：

```go
reg, err := sproutrpc.NewNacosRegistry(sproutrpc.NacosConfig{...})
if err != nil {
	log.Panic("cannot create the Nacos registry")
}
srv.Registry = reg
```

- [ ] **Step 3: 确认实例已被自动登记**

```bash
curl -s "http://127.0.0.1:8848/nacos/v1/ns/instance/list?serviceName=demo.Greeter&groupName=DEFAULT_GROUP&healthyOnly=false"
```

Expected: 返回的 `hosts` 里有 `ip` 与 `port` 非空、`healthy: true` 的实例。**这一步不得手工注册**——自动登记是本次改动的核心。

- [ ] **Step 4: 客户端经 Nacos 发现并调用**

在 `mimo` 模块内再写一个临时客户端：

```go
// Command tmpdisc is a temporary verification of the discovery through Nacos.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	sproutrpc "github.com/wxy365/sprout/rpc"
)

type helloReq struct {
	Name string `pb:"1"`
}

type helloResp struct {
	Greeting string `pb:"1"`
}

func main() {
	reg, err := sproutrpc.NewNacosRegistry(sproutrpc.NacosConfig{Servers: []string{"127.0.0.1:8848"}})
	if err != nil {
		fmt.Println("cannot create the registry:", err)
		os.Exit(1)
	}
	client, err := sproutrpc.NewClient("demo.Greeter", sproutrpc.WithRegistry(reg))
	if err != nil {
		fmt.Println("cannot create the client:", err)
		os.Exit(1)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hello := sproutrpc.Doer[helloReq, helloResp](client, "Hello")
	resp, err := hello(ctx, &helloReq{Name: "wxy"})
	if err != nil {
		fmt.Println("the call failed:", err)
		os.Exit(1)
	}
	fmt.Println("unary ->", resp.Greeting)
}
```

Run: `cd /Users/wangxiaoyan/Works/git/workspace/mimo && env -u GOROOT go run ./tmpdisc`

Expected: `unary -> hello wxy`。

- [ ] **Step 5: 确认停止后实例已注销**

停止服务端进程，再查一次实例列表：

```bash
curl -s "http://127.0.0.1:8848/nacos/v1/ns/instance/list?serviceName=demo.Greeter&groupName=DEFAULT_GROUP&healthyOnly=false"
```

Expected: `hosts` 为空数组。

- [ ] **Step 6: 验证鉴权模式**

在 `/tmp/nacos/conf/application.properties` 里开启鉴权：

```bash
sed -i '' 's|^nacos.core.auth.enabled=false|nacos.core.auth.enabled=true|' /tmp/nacos/conf/application.properties
sed -i '' 's|^nacos.core.auth.server.identity.key=$|nacos.core.auth.server.identity.key=serverIdentity|' /tmp/nacos/conf/application.properties
sed -i '' 's|^nacos.core.auth.server.identity.value=$|nacos.core.auth.server.identity.value=security|' /tmp/nacos/conf/application.properties
sed -i '' 's|^nacos.core.auth.plugin.nacos.token.secret.key=$|nacos.core.auth.plugin.nacos.token.secret.key=SecretKey012345678901234567890123456789012345678901234567890123456789|' /tmp/nacos/conf/application.properties
```

清空数据目录并重启（Nacos 2.4 不再自动创建默认用户，必须手工创建）：

```bash
cd /tmp/nacos && bash bin/shutdown.sh
"/Users/wangxiaoyan/.minimax/bin/mavis-trash" -- /tmp/nacos/data
export JAVA_HOME=/Users/wangxiaoyan/Library/Java/JavaVirtualMachines/corretto-1.8.0_462/Contents/Home
cd /tmp/nacos && bash bin/startup.sh -m standalone
```

等就绪后创建初始管理员：

```bash
curl -s -X POST "http://127.0.0.1:8848/nacos/v1/auth/users/admin" \
  -H 'serverIdentity: security' -d "username=nacos&password=nacos"
```

Expected: `{"username":"nacos","password":"nacos"}`。

给验证程序加上凭据：`NacosConfig{Servers: [...], Username: "nacos", Password: "nacos"}`，重跑 Step 2~5。

Expected: 登记、发现、调用、注销全部成功。

- [ ] **Step 7: 清理验证环境**

```bash
cd /tmp/nacos && bash bin/shutdown.sh
cd /tmp/nacos && "/Users/wangxiaoyan/.minimax/bin/mavis-trash" --no-preserve -- .
"/Users/wangxiaoyan/.minimax/bin/mavis-trash" -- /tmp/nacos-server-2.4.3.tar.gz
"/Users/wangxiaoyan/.minimax/bin/mavis-trash" -- /Users/wangxiaoyan/Works/git/workspace/mimo/tmpreg
"/Users/wangxiaoyan/.minimax/bin/mavis-trash" -- /Users/wangxiaoyan/Works/git/workspace/mimo/tmpdisc
```

确认 8848 与 9090 端口已释放：

```bash
lsof -nP -iTCP:8848 -sTCP:LISTEN 2>/dev/null | head -2
lsof -nP -iTCP:9090 -sTCP:LISTEN 2>/dev/null | head -2
```

Expected: 两条都没有输出。

- [ ] **Step 8: 更新 CLAUDE.md**

在 `/Users/wangxiaoyan/Works/git/workspace/CLAUDE.md` 的 `### gRPC (sprout/rpc)` 小节里，在"公共 API"那一条之后追加一条：

```markdown
- **服务端登记**：`Server.Registry` 为 nil 时不登记；配置了 `app.grpc_servers[].registry` 时随应用启动登记、随应用停止注销，登记名就是 gRPC 服务名，与客户端的默认查找名一致。`RegistryStrict` 为 true 时登记失败即启动失败，默认只告警。`RegistryIP` 为空时从监听地址推导，通配地址则探测本机出站地址。
```

- [ ] **Step 9: 跑最终的全量验证**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
env -u GOROOT go build ./... && env -u GOROOT go vet ./... && env -u GOROOT go test -count=1 ./... && env -u GOROOT go test -race ./...
```

然后做脱离工作区的验证：

```bash
rm -rf /tmp/standalone-reg && mkdir -p /tmp/standalone-reg
cd /Users/wangxiaoyan/Works/git/workspace/sprout && git archive HEAD | tar -x -C /tmp/standalone-reg
cd /tmp/standalone-reg && env -u GOROOT GOWORK=off GOPROXY=off go build ./... && env -u GOROOT GOWORK=off GOPROXY=off go vet ./... && env -u GOROOT GOWORK=off GOPROXY=off go test -count=1 ./...
```

Expected: 全部通过，无输出即成功。

- [ ] **Step 10: 提交**

```bash
cd /Users/wangxiaoyan/Works/git/workspace/sprout
git add docs/superpowers/specs/2026-11-20-sprout-grpc-registry-registration-design.md
git diff --cached --stat
git commit -m "docs(rpc): record the deviations found while implementing the registration"
```

如果设计文档与实现没有出入，这一步可以没有提交——此时跳过 `git add` 与 `git commit`，在最终汇报里说明。

CLAUDE.md 不在 git 仓库内，单独修改即可，不要放进任何仓库的提交。
