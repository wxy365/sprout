# 真实 Nacos 端到端验证记录：gRPC 服务端自动登记

本文件记录「**gRPC 服务端随应用启动自动把自己登记到注册中心（Nacos），随应用停止注销**」
这个功能的端到端验证结果。验证在一台**真实的 Nacos 2.4.3 standalone** 上进行，两轮
（无鉴权 / 开启鉴权）都完整跑通。

设计规格见 [`../specs/2026-11-20-sprout-grpc-registry-registration-design.md`](../specs/2026-11-20-sprout-grpc-registry-registration-design.md)。

## 结论

| 环节 | 无鉴权 | 开启鉴权 |
|---|---|---|
| 服务端启动后自动登记实例 | ✅ | ✅ |
| 等过心跳超时后实例仍 `healthy: true` | ✅ | ✅ |
| 客户端经 Nacos 发现并调用 | ✅ | ✅ |
| 服务端停止后实例注销 | ✅ | ✅ |

**全程没有调用过任何手工注册接口** —— 实例是应用启动时自己登记上去的。
没有发现 sprout 侧的实现缺陷。

## 环境

| 项 | 值 |
|---|---|
| Nacos | 2.4.3 standalone（官方发行版 + `bin/startup.sh -m standalone`） |
| JDK | GraalVM JDK 23（默认 `java` 也可，Nacos 2.4.3 要求 JDK 8+） |
| Nacos 首次启动就绪 | 约 70 秒（健康检查探测 14 次） |
| Nacos 开启鉴权后启动就绪 | 约 85 秒（健康检查探测 17 次） |
| 验证服务端 | 端口 9091，服务端名 `regtest` |

就绪判定一律用 `/nacos/v1/console/health/readiness` 轮询，不用固定 sleep。

> 端口与服务端名的选择：`applyConfig` 对**端口**是「配置覆盖代码」，对
> `Registry`/`RegistryStrict`/`RegistryIP` 才是「代码覆盖配置」（设计规格 §5.4）。
> 若沿用服务端名 `grpc`，工作区里 `mimo` 的配置会在第二次 `applyConfig` 时把代码设的端口
> 改回去，所以改用一个不匹配任何配置项的名字。

## 环节一：自动登记

服务端以通配地址 `:9091` 监听，因此登记用的 IP 走的是「探测本机出站地址」分支
（设计规格 §5.2 第 3 步）——这条分支在真实环境里被真实执行到了。

```json
{"name":"DEFAULT_GROUP@@demo.Greeter","groupName":"DEFAULT_GROUP","cacheMillis":10000,
 "hosts":[{"instanceId":"192.168.3.10#9091#DEFAULT#DEFAULT_GROUP@@demo.Greeter",
 "ip":"192.168.3.10","port":9091,"weight":1.0,"healthy":true,"enabled":true,"ephemeral":true,
 "clusterName":"DEFAULT","serviceName":"DEFAULT_GROUP@@demo.Greeter",
 "metadata":{"server":"regtest","service":"demo.Greeter"},
 "instanceHeartBeatInterval":5000,"instanceHeartBeatTimeOut":15000,"ipDeleteTimeout":30000}],
 "lastRefTime":1795968894276,"valid":true}
```

| 断言 | 结果 |
|---|---|
| `hosts` 里有该实例 | ✅ 1 个 |
| `ip` / `port` 非空 | ✅ `192.168.3.10` / `9091` |
| `healthy` / `enabled` | ✅ `true` / `true` |
| `ephemeral` | ✅ `true`（临时实例，由心跳维持存活） |
| `metadata` 含 `server` / `service` | ✅ `{"server":"regtest","service":"demo.Greeter"}` |
| `instanceHeartBeatInterval` / `TimeOut` | ✅ `5000` / `15000` |

登记的 IP 是本机出站地址 `192.168.3.10` 而不是 `127.0.0.1`，印证了出站地址探测
确实走到了。

## 环节二：等过心跳超时再回查（核心断言）

只看「登记后立刻查一次是 `healthy: true`」**证明不了心跳是好的**：Nacos 会在
`instanceHeartBeatTimeOut = 15000` 毫秒后把没有心跳的实例判为不健康并摘除。
所以必须在**明显超过 15 秒之后**再查一次。

| 查询 | 相对首次的间隔 | 结果 |
|---|---|---|
| #1 登记后立刻 | — | `healthy: true` |
| #2 | 31.9 秒 | ✅ 实例仍在，`healthy: true` |
| #3 | 106.9 秒（6 个心跳间隔） | ✅ 实例仍在，`healthy: true` |

间隔由两次响应里的 `lastRefTime` 相减得出（`1795968926134 - 1795968894276 = 31858` 毫秒，
`1795969001144 - 1795968894276 = 106868` 毫秒），说明 Nacos 侧的数据确实刷新过，
不是缓存没过期造成的假象。

> **反向对照**：同一套 Nacos 上，用 `POST` 而不是 `PUT` 打心跳时，连发 4 次全部返回
> `501 {"status":501,"error":"Not Implemented","message":"no such api:POST:/nacos/v1/ns/instance/beat"}`，
> 实例在 15 秒后 `healthy=false`；完全不发心跳同样 `healthy=false`。
> 也就是说「坏心跳必然在 15 秒后掉线」，上面 31.9 秒 / 106.9 秒仍健康是一次真正的阳性对照。

## 环节三：客户端经 Nacos 发现并调用

客户端**没有**直连地址，是通过注册中心拿到 `192.168.3.10:9091` 后发起的调用：

```
$ ./tmpdisc
unary -> hello wxy
```

## 环节四：停止后注销

```bash
$ kill -TERM "$pid"
$ sleep 4
$ ps -p "$pid" -o pid,command     # 进程已退出
$ lsof -nP -iTCP:9091 -sTCP:LISTEN  # 空 = 端口已释放
```

```json
{"name":"DEFAULT_GROUP@@demo.Greeter","hosts":[],"lastRefTime":1795969013053,"valid":true}
```

`hosts` 为空数组，实例已注销。只等了 4 秒，**远小于 15 秒的心跳超时**，因此这个空数组
只能来自显式注销，不是超时摘除造成的。

服务端日志里没有任何登记失败或心跳失败的告警。

## 环节五：开启鉴权

开启 `nacos.core.auth.enabled` 并清空数据目录重启 Nacos 后：

- Nacos 2.4 **不再自动创建默认用户**，必须手工创建管理员：
  ```bash
  curl -s -X POST "http://127.0.0.1:8848/nacos/v1/auth/users/admin" \
    -H 'serverIdentity: security' -d "username=nacos&password=nacos"
  ```
- 服务端带 `Username` / `Password` 启动后，登记、**等过 42.5 秒回查仍 `healthy: true`**、
  发现、调用、注销五项全部通过；查询实例列表的 URL 必须带 `accessToken` 参数，否则返回 403。
- 建完管理员后**第一次**登录可能报 `User nacos not found`，几秒后重试即正常 —— 这是 Nacos
  的用户缓存刷新时序，与 sprout 无关。

## 复现方式

```bash
# 1. 启动 Nacos
cd /tmp/nacos && export JAVA_HOME=$(/usr/libexec/java_home -v 23) && bash bin/startup.sh -m standalone
for i in $(seq 1 90); do
  code=$(curl -s --max-time 5 -o /dev/null -w "%{http_code}" \
    "http://127.0.0.1:8848/nacos/v1/console/health/readiness")
  [ "$code" = "200" ] && echo "Nacos 就绪" && break
  sleep 5
done

# 2. 起一个带注册中心的服务端（Server.Registry = NewNacosRegistry(...)）
# 3. 查实例列表，确认自动登记
curl -s "http://127.0.0.1:8848/nacos/v1/ns/instance/list?serviceName=demo.Greeter&groupName=DEFAULT_GROUP&healthyOnly=false"
# 4. 等 30 秒以上，再查一次，确认仍然 healthy
# 5. 用 NewClient(..., WithRegistry(reg)) 经注册中心发现并调用
# 6. 停掉服务端，再查一次，确认 hosts 为空
```

## 本轮没有覆盖的路径

- **配置驱动的登记路径**（`app.grpc_servers[].registry` → `newRegistryFromConfig`）
  没有对真实 Nacos 跑过 —— 走的是与代码设置 `Server.Registry` 不同的分支。
- **登记失败的非严格 / 严格两条策略**没有在真实 Nacos 上触发过。
- **SIGKILL 强杀**场景未实测（SIGTERM 已验证）。实例是 `ephemeral: true`，
  强杀后由注册中心的心跳超时兜底摘除。
- 开启鉴权那一轮没有做 90 秒级的长浸泡。
