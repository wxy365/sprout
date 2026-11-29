# sprout/rpc 服务端自动注册设计

日期：2026-11-20
状态：待评审
相关文档：`2026-11-17-sprout-grpc-design.md`（gRPC 集成的总体设计）

---

## 1. 背景

`sprout/rpc` 当前只实现了注册中心的**发现**一侧：`Registry` 接口只有 `Discover`，
客户端通过 `WithNacos` 或 `WithRegistry` 从注册中心拿到服务提供者列表。

服务提供者一侧是空的。gRPC 服务端不会把自己登记到注册中心，因此使用 Nacos 时，
部署方必须手工调用 Nacos 的开放 HTTP API 注册实例（`POST /nacos/v1/ns/instance`），
否则客户端按服务名查找时永远查不到任何实例。2026-11-19 的真实 Nacos 端到端验证
正是这样手工注册后才跑通的。

本设计补齐服务端一侧：gRPC 服务端随应用启动时把自己登记到注册中心，随应用停止
时注销，进程意外退出时由注册中心的心跳超时兜底摘除。

## 2. 目标

- gRPC 服务端能自动向注册中心登记自己，登记名与客户端默认查找名一致。
- 登记与注销跟随服务端生命周期，不泄漏实例。
- 注册中心不可用时不拖垮业务，服务仍能启动并被直连访问。
- 登记的实现可插拔，Nacos 之外的自定义注册中心同样能接入。
- 保留现有配置驱动风格：连接参数可写在配置节里，代码字段可覆盖。

## 3. 非目标

- 不支持 Nacos 之外的注册中心实现（如 Consul、Etcd）。接口留出扩展空间，但不预置实现。
- 不实现配置中心（Config Center）能力。
- 不实现跨注册中心的同步或双注册。
- 不改变 gRPC 服务端暴露的 gRPC 协议面，也不新增拦截器语义。

## 4. 接口变更

`Registry` 接口增加两个方法：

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

### 4.1 这是一个破坏性变更

现有只实现了 `Discover` 的自定义 `Registry` 实现将无法编译。接受这个代价的理由是：
注册与发现本就是同一个注册中心契约的两面，拆成两个接口会让"这个注册中心能不能
用"变成两个问题。已知的实现方是包内的 `fakeRegistry`，随本次改动一起更新。

包外的使用者需要补两个方法。若某个实现只做发现，注册与注销可以返回
`errs.New("... does not support registration")`，客户端侧的行为完全不变。

### 4.2 实例结构复用

登记沿用现有的 `Instance` 结构，不新增类型：

```go
type Instance struct {
    Addr     string            // 实例地址，形如 host:port
    Healthy  bool
    Weight   float64
    Metadata map[string]string
}
```

登记时 `Addr` 携带注册中心应当登记的地址，实现方从它解析出 IP 与端口。

## 5. 服务端接入

### 5.1 Server 的新增字段

```go
type Server struct {
    // ... 现有字段 ...

    // Registry 是服务注册中心。为 nil 时该服务端不向注册中心登记自己。
    Registry Registry
    // RegistryStrict 为 true 时，登记失败即启动失败。
    // 默认 false，即登记失败只告警，服务照常启动。
    RegistryStrict bool
    // RegistryIP 是向注册中心登记的 IP。为空时从监听地址推导。
    RegistryIP string
}
```

字段是公开的，与 `Name`、`Port` 等既有字段一致，使用者可以直接赋值。

### 5.2 登记地址的确定顺序

1. `Server.RegistryIP` 显式配置了非空值 → 用它。
2. 否则从监听地址推导：监听地址的主机部分能解析成合法 IP 且不是通配地址（`0.0.0.0` / `::`）→ 直接用它（主机名不行，客户端连不上）。
3. 否则探测本机出站 IP：以 UDP 方式连接一个外部地址（不实际发包），取本地源地址的 IP。探测出来的地址**也会做一次可用性校验**：空地址、通配地址、解析不出来的字符串、链路本地地址（`169.254.0.0/16` / `fe80::/10`）与组播地址都不可用，回环地址可用。

第 3 步的校验比第 2 步更严。链路本地地址不跨链路路由、组播地址不是单播目标，
两者登记出去客户端都连不上，表现出来就是「登记成功却静默不可用」，因此探测出来的
地址要拒掉它们。回环地址不拒：客户端与服务端同机时它就是正确的地址，某些隔离的
容器里到外网的路由也走回环。第 2 步只用「能解析成合法 IP 且不是通配地址」判定，
绑在链路本地地址上的监听器照旧直接采用。

端口一律用服务端**实际监听**的端口，因此 `Port` 配 0（由系统分配）时登记的端口也是
分配到的那个真实端口。

第 3 步在多网卡容器环境里可能取到非预期的网卡，因此显式配置 `RegistryIP` 是
推荐做法；配置节里对应 `registry.ip`。

### 5.3 配置节

`app.grpc_servers` 的每一项新增 `registry` 子节：

```json
{
  "app": {
    "grpc_servers": [
      {
        "name": "grpc",
        "port": 9090,
        "registry": {
          "type": "nacos",
          "servers": ["127.0.0.1:8848"],
          "namespace": "",
          "group": "DEFAULT_GROUP",
          "username": "nacos",
          "password": "nacos",
          "ip": "",
          "heartbeat_interval": 5000,
          "strict": false
        }
      }
    ]
  }
}
```

| 字段 | 含义 | 默认值 |
|---|---|---|
| `type` | 注册中心类型，目前只有 `nacos` | `nacos` |
| `servers` | 注册中心地址列表 | 无，必填 |
| `namespace` | 命名空间 ID | 空（public） |
| `group` | 服务分组 | `DEFAULT_GROUP` |
| `username` / `password` | 登录凭据，为空则不登录 | 空 |
| `ip` | 登记用的 IP | 空，按 5.2 推导 |
| `heartbeat_interval` | 心跳间隔，毫秒 | `5000` |
| `strict` | 登记失败是否导致启动失败 | `false` |

`registry` 子节缺省时，服务端不向任何注册中心登记自己，行为与现在一致。

配置节里的 `heartbeat_interval` 与 `NacosConfig.Interval` 是两回事：后者是**客户端**
轮询实例列表的间隔，默认 5 秒；前者是**服务端**维持实例存活的心跳间隔，默认同样是
5 秒。两者分别作用于同一个结构体的不同用途，实现时以独立字段承载，不复用。

### 5.4 代码与配置的优先级

配置在 `NewServer` 与 `Start` 时都会读取，因此规则是：

- `NewServer` 先用配置填充字段；使用者在 `NewServer` 之后显式赋值的字段不被配置覆盖。
- `Start` 里再读一次配置时，只填充**仍为零值**的字段：`Registry` 为 nil 才填，
  `RegistryStrict` 为 false 才填，`RegistryIP` 为空才填。

这条规则与既有的 `applyConfig`（端口等字段是配置覆盖代码）不同，因为登记行为
的决策方是应用代码而不是部署配置；文档中明确说明这一点。

### 5.5 使用方式

```go
srv := sproutrpc.NewServer("grpc")
srv.Port = 9090
// 显式指定注册中心时覆盖配置节
reg, err := sproutrpc.NewNacosRegistry(sproutrpc.NacosConfig{
    Servers: []string{"127.0.0.1:8848"},
    Group:   "DEFAULT_GROUP",
})
if err != nil {
    return err
}
srv.Registry = reg
srv.RegistryStrict = true
app := &sprout.App[*appCtx]{Name: "demo", Runners: []sprout.Runner{srv}}
```

`NewNacosRegistry` 返回 `(Registry, error)` 两个值：注册中心配置有问题时
（例如没有配置服务端地址）它返回错误，不能直接赋给 `srv.Registry`。

---

## 6. 登记粒度

按 **gRPC 服务名** 登记，即 `Service.Name`（例如 `demo.Greeter`）。

- 一个 gRPC 服务端可以挂载多个服务，每个服务各登记一次，登记的地址相同。
- 客户端的 `registryService` 默认就等于 gRPC 服务名，因此客户端零配置即可发现。
- 多个实例（不同 IP 或不同端口）登记同一个服务名时，由注册中心自行处理。

登记名与 gRPC 服务名不做映射。客户端若用 `WithRegistryService` 指定了别的名字，
服务端不会自动跟随——这属于运维侧的一致性责任。

---

## 7. 生命周期与失败策略

### 7.1 登记时机

`Server.Start()` 的顺序调整为：

1. `applyConfig()`（读配置）
2. `buildGrpcServer()`
3. `net.Listen()` —— 拿到实际端口
4. **登记**：对每个已挂载的服务，用实际地址登记一次
5. `gs.Serve(lis)` —— 开始服务

登记必须在 `net.Listen` 之后，因为登记需要真实端口。

登记失败且处于严格模式时，`Start()` **必须先关闭监听器再返回错误**，否则监听套接字
会泄漏——端口被占住而服务并未启动，进程内的下一次重试也会因"地址已使用"失败。
非严格模式下监听器继续使用，不受影响。

### 7.2 注销时机

`Server.Stop(ctx)`：

1. 停止心跳、注销全部已登记的实例
2. `GracefulStop()`

注销先于停止服务，这样在服务端真正关闭之前，注册中心里就已经看不到它了，减少
客户端拿到即将失效实例的概率。注销失败只告警——进程即将退出，重试没有意义。

服务端从未成功启动过（底层 grpc 服务端尚未创建）时，不会存在已登记的实例，
此时直接返回，不做注销。

`Stop` 由 gRPC 服务端**自己的信号处理器**调用：`App` 不替组件调用 `Stop`，
只负责**等**。

`App.Run()` 在前台组件返回后会等待其余 runner 结束（有上限，默认 30 秒），
因此 gRPC 服务端的注销与优雅停止能够走完，进程不会在注销往返途中退出。
等待是硬上限：某个组件异常不返回或永远不返回时，进程退出不会被无限期挂住。
没有 runner 的纯 HTTP 应用不做任何等待，退出行为与接入登记之前完全一致。

HTTP 服务端的 `start()` 不等 `Shutdown` 收尾，因此这条等待保证的是
**gRPC 服务端的注销**能够完成，不保证 HTTP 服务端的优雅停机已经结束。

### 7.3 登记失败

| `RegistryStrict` | 行为 |
|---|---|
| `false`（默认） | 记录 `log.Warn`，服务端照常启动并提供服务 |
| `true` | `Start()` 返回错误，服务端不进入 `Serve`，应用启动失败 |

选择默认宽松的理由：注册中心故障不应该让整个业务起不来。服务端仍可被直连访问，
只是经注册中心的客户端暂时发现不了它。严格模式留给那些"服务不可被发现即等同于
不可用"的部署场景。

严格模式下的错误用 `errs` 包装，带上注册中心与服务名，便于定位。

---

## 8. Nacos 的登记实现

### 8.1 复用的部分

`nacosRegistry` 已经实现了访问令牌的管理（`accessToken` 方法）：首次使用或令牌
过期时调用 `/nacos/v1/auth/login`，并在过期前一分钟重新登录。登记与注销直接复用
这套逻辑，因此鉴权开启与关闭两种模式共用同一份代码路径。

刷新时刻取「过期前 60 秒」与「过期前一半」中较早的那个：令牌的有效期短于
60 秒时，提前 60 秒刷新等于每次请求都重新登录，令牌在有效期内一次也用不上，
白白多出一倍的请求。

### 8.2 登记

```
POST /nacos/v1/ns/instance
     ?serviceName={gRPC 服务名}
     &groupName={group}
     &ip={ip}
     &port={port}
     &ephemeral=true
```

返回体为 `ok`。`namespaceId` 在配置了命名空间时一并带上。

登记时在实例的元数据里带上服务端名与服务名，便于在注册中心控制台上辨认实例
的归属，例如 `{"server": "grpc", "service": "demo.Greeter"}`。

实例登记为**临时实例**（`ephemeral=true`）。临时实例由注册方通过心跳维持存活，
进程意外退出且不再续约时，注册中心在心跳超时（默认 15 秒）后自动摘除该实例。
这让"进程崩了但实例还在注册中心里"的问题不需要额外机制去解决。

### 8.3 心跳

登记成功后，`nacosRegistry` 为该实例启动一个 goroutine，按 `HeartbeatInterval`
（默认 5 秒）发送一次心跳：

```
PUT /nacos/v1/ns/instance/beat
     ?serviceName={gRPC 服务名}
     &groupName={group}
     &ip={ip}
     &port={port}
     &beat={心跳 JSON}
```

心跳接口只暴露 `PUT`。用 `POST` 打过去，Nacos 会返回 `501 Not Implemented`
（`no such api:POST:/nacos/v1/ns/instance/beat`），实例不会续约，于是被注册中心
在心跳超时（默认 15 秒）后摘除。

心跳 JSON 形如：

```json
{"serviceName":"demo.Greeter","ip":"127.0.0.1","port":"9090",
 "cluster":"DEFAULT","weight":1.0,"metadata":{},"scheduled":true}
```

`port` 是**字符串**：Nacos 的心跳体里端口以字符串承载，实现与真实 Nacos
的交互实测通过。

心跳由注册中心适配器内部承担，而不是由 `Server` 统一驱动。理由是心跳是注册中心
协议的一部分（Nacos 有，别的注册中心未必有），放在适配器内部可以让 `Server` 与
具体注册中心解耦。`Registry` 接口因此不需要额外的 `KeepAlive` 方法。

心跳失败时记录 `log.Warn` 并继续重试。连续失败达到阈值（3 次）时升级为一条
`log.Error`，说明失败已经升级；**升级只做一次**，之后的连续失败降级为
`log.Debug`，直到成功一次后重置计数。注册中心长时间不可达时，每次失败都打
`log.Error` 会变成每 5 秒一条的持续噪音，把真正的新问题淹没掉。
但服务端**不主动注销自己**——注册中心的超时摘除机制才是实例存活的
权威依据，服务端单方面摘除会在注册中心短暂不可达时造成不必要的服务下线。

### 8.4 注销

```
DELETE /nacos/v1/ns/instance
       ?serviceName={gRPC 服务名}
       &groupName={group}
       &ip={ip}
       &port={port}
       &ephemeral=true
```

注销前先停止该实例的心跳 goroutine。

### 8.5 登记项的状态

`nacosRegistry` 需要记住已登记的实例以便注销，并管理心跳 goroutine：

```go
type nacosRegistry struct {
    // ... 现有字段 ...
    // registered 是已登记的实例，键为 "服务名@地址"。
    registered map[string]*registeredInstance
    // mu 保护下面的状态。
    mu sync.Mutex
}

// registeredInstance 是一个已登记的实例及其心跳。
type registeredInstance struct {
    service  string
    instance Instance
    cancel   context.CancelFunc
}
```

登记与注销都需要令牌，因此 `accessToken` 的令牌缓存也要纳入同一把锁，避免并发
重复登录。

---

## 9. 错误处理与可观测性

| 场景 | 处理 |
|---|---|
| 登记失败（非严格模式） | `log.Warn`，服务端继续启动 |
| 登记失败（严格模式） | `Start()` 返回 `errs` 错误，服务端不启动 |
| 心跳失败 | `log.Warn`；连续 3 次失败升级为一条 `log.Error`，之后的连续失败降级为 `log.Debug`，继续重试 |
| 注销失败 | `log.Warn`，进程即将退出，不重试 |
| 探测出站 IP 失败（或探测结果不可用） | 拿不到可登记的地址，登记失败（按失败策略处理） |
| 注册中心不可达 | 表现为登记失败或心跳失败，走上面的路径 |

日志统一用 `github.com/wxy365/basal/log`，不引入第二套日志库。日志里带上服务名、
注册中心地址与实例地址，便于排查。

登记成功时打一条 `log.Info`，带上 gRPC 服务名、服务端名与实例地址，
运维从应用日志就能确认「登记了哪个服务、什么地址」，不必反过来查注册中心的
控制台。服务端这一层拿不到注册中心地址（注册中心封装在适配器内部），
它由状态码类的错误信息覆盖：Nacos 返回任何非 200 时，错误里带上注册中心的
host 与请求路径，多集群或 `servers` 配错时能判断打到了哪一个 Nacos。

---

## 10. 测试策略

### 10.1 单元测试

- `fakeRegistry` 补齐 `Register` 与 `Deregister`，记录调用序列。
- 服务端登记：启动后应登记每个已挂载的服务；停止后应注销。
- 严格模式：登记返回错误时，严格模式启动失败、非严格模式启动成功。
- 地址推导：显式 IP、具体监听地址、通配地址三种输入各自得到预期结果。
- Nacos 适配器：用 `httptest` 起一个假的 Nacos，验证登记、注销、心跳三类请求的
  HTTP 方法、路径与查询参数；验证令牌过期后会重新登录。

### 10.2 端到端验证

需要真实 Nacos（standalone 即可）。2026-11-19 已经验证过客户端的发现链路，
本次补齐服务端登记后，需要重新验证一条完整链路：

1. 启动带注册中心的 gRPC 服务端
2. 从 Nacos 的实例列表接口确认实例已登记（不需要手工注册）
3. 客户端用 `WithNacos` 调用一元方法与双向流式方法
4. 停止服务端，确认实例已从注册中心注销

鉴权开启与关闭两种模式都要覆盖。

### 10.3 回归

`sprout/rpc` 的全部测试加上竞态检测（`-race`），因为登记与注销涉及 goroutine
与共享状态。

---

## 11. 兼容性与迁移

- **`Registry` 接口是破坏性变更**：只实现了 `Discover` 的实现方需要补两个方法。
  不支持登记的实现返回明确的错误即可，客户端行为不变。
- **`Server` 的新增字段都是零值安全**：`Registry` 为 nil、`RegistryStrict` 为
  false、`RegistryIP` 为空时，服务端行为与现在完全一致——不登记自己。
- **配置节是新增的**：`app.grpc_servers[].registry` 缺省不影响现有部署。
- 文档：`CLAUDE.md` 的 gRPC 小节补充服务端登记的说明与配置表。

---

## 12. 未决事项

无。设计层面的选择已在评审前完成确认：接口形态、失败策略、地址推导、配置方式。

实施细节（心跳 JSON 的字段、错误文案、配置键的最终命名）在实现计划里确定，
若与本文冲突，以实现计划为准并回头修订本文。
