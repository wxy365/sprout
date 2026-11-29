package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wxy365/basal/errs"
	"github.com/wxy365/basal/log"
)

// NacosConfig 是 Nacos 注册中心的配置。
//
// 该类型直接声明在本文件里，api.go 只汇总它的用法
// （WithNacos、NewNacosRegistry），不再导出一次别名。
type NacosConfig struct {
	// Servers 是 Nacos 服务端地址列表，例如 "127.0.0.1:8848"。
	Servers []string
	// Namespace 是命名空间 ID。
	Namespace string
	// Group 是服务分组，默认 DEFAULT_GROUP。
	Group string
	// Username 是登录用户名，为空时不登录。
	Username string
	// Password 是登录密码。
	Password string
	// Interval 是实例列表的轮询间隔，默认 5 秒。
	Interval time.Duration
	// HeartbeatInterval 是维持实例存活的心跳间隔，默认 5 秒。
	// 它只作用于服务端的登记，客户端不使用该字段。
	HeartbeatInterval time.Duration
	// Service 是注册中心侧的服务名，默认与 gRPC 服务名相同。
	Service string
}

// WithNacos 让客户端通过 Nacos 发现服务提供者。
//
// The exported wrapper WithNacos is declared in api.go, which collects the
// public API surface of the package.
func withNacos(cfg NacosConfig) ClientOption {
	return func(o *clientOptions) {
		o.registryService = cfg.Service
		o.nacos = &cfg
	}
}

// nacosRegistry 通过 Nacos 的开放 HTTP API 发现服务提供者。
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
	// registered 是已登记的实例，键为 "服务名@地址"。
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

// NewNacosRegistry 创建一个 Nacos 注册中心。
//
// The exported wrapper NewNacosRegistry is declared in api.go, which collects
// the public API surface of the package.
func newNacosRegistry(cfg NacosConfig) (Registry, error) {
	if len(cfg.Servers) == 0 {
		return nil, errs.New("The Nacos registry has no server")
	}
	if cfg.Group == "" {
		cfg.Group = "DEFAULT_GROUP"
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	return &nacosRegistry{
		cfg:        cfg,
		client:     &http.Client{Timeout: 10 * time.Second},
		registered: map[string]*registeredInstance{},
	}, nil
}

// Discover 订阅实例列表，按间隔轮询并在实例集合变化时推送。
func (r *nacosRegistry) Discover(ctx context.Context, service string) (<-chan []Instance, error) {
	ch := make(chan []Instance, 1)
	go r.poll(ctx, service, ch)
	return ch, nil
}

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
	// 实例的元数据以 JSON 传给注册中心，便于在注册中心控制台上辨认实例的归属。
	// Nacos 的服务端先按 JSON 对象解析元数据，解析不了才回退到 key=value 的形式。
	if len(instance.Metadata) > 0 {
		raw, err := json.Marshal(instance.Metadata)
		if err != nil {
			return errs.Wrap(err, "Cannot serialize the metadata of the instance [{0}] of the service [{1}]", instance.Addr, service)
		}
		q.Set("metadata", string(raw))
	}
	if token, err := r.accessToken(ctx); err != nil {
		return err
	} else if token != "" {
		q.Set("accessToken", token)
	}
	body, err := r.request(ctx, http.MethodPost, "/nacos/v1/ns/instance", q)
	if err != nil {
		return errs.Wrap(err, "Cannot register the instance [{0}] of the service [{1}] to Nacos", instance.Addr, service)
	}
	if string(body) != "ok" {
		return errs.New("The Nacos registry refused to register the instance [{0}] of the service [{1}]", instance.Addr, service)
	}

	// 登记成功后维持心跳，让注册中心在进程意外退出后自动摘除该实例。
	beatCtx, cancel := context.WithCancel(context.Background())
	key := registrationKey(service, instance.Addr)
	r.mu.Lock()
	if old, ok := r.registered[key]; ok {
		// 同一个实例重复登记时，先停掉上一个心跳，否则它的 goroutine 会一直跑到进程退出。
		old.cancel()
	}
	r.registered[key] = &registeredInstance{service: service, instance: instance, cancel: cancel}
	r.mu.Unlock()
	go r.heartbeat(beatCtx, service, instance)
	return nil
}

// Deregister 注销一个服务提供者实例，并停止维持该实例存活的心跳。
func (r *nacosRegistry) Deregister(ctx context.Context, service string, instance Instance) error {
	key := registrationKey(service, instance.Addr)
	r.mu.Lock()
	if entry, ok := r.registered[key]; ok {
		entry.cancel()
		delete(r.registered, key)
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
	if _, err := r.request(ctx, http.MethodDelete, "/nacos/v1/ns/instance", q); err != nil {
		return errs.Wrap(err, "Cannot deregister the instance [{0}] of the service [{1}] from Nacos", instance.Addr, service)
	}
	return nil
}

// heartbeat 定期发送心跳，维持实例在注册中心里的存活状态。
func (r *nacosRegistry) heartbeat(ctx context.Context, service string, instance Instance) {
	host, port, err := splitInstanceAddr(instance.Addr)
	if err != nil {
		log.ErrorErrF("Cannot keep the instance [{0}] of the service [{1}] alive", err, instance.Addr, service)
		return
	}
	ticker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer ticker.Stop()
	failures := 0
	// escalated 表示失败计数已经达到阈值并升级过一次。
	// 升级只做一次：注册中心长时间不可达时，每次失败都打 Error 会变成
	// 每隔一个心跳周期一条的持续噪音。
	escalated := false
	for {
		select {
		case <-ctx.Done():
			// 实例已注销，心跳随之结束，这不是心跳失败。
			return
		case <-ticker.C:
		}
		// 发心跳前先确认上下文没有被取消，避免把主动中止算成心跳失败。
		if ctx.Err() != nil {
			return
		}
		beatErr := r.beat(ctx, service, host, port, instance)
		if beatErr == nil {
			// 成功一次就重置计数，下一轮连续失败会重新走升级流程。
			failures = 0
			escalated = false
			continue
		}
		if errors.Is(beatErr, context.Canceled) {
			// 心跳因为注销而中止，不计失败，也不打日志。
			return
		}
		failures++
		switch {
		case failures < 3:
			log.WarnErrF("Cannot keep the instance [{0}] of the service [{1}] alive", beatErr, instance.Addr, service)
		case !escalated:
			// 达到阈值，升级为一条 Error，说明失败已经升级过。
			log.ErrorErrF("Cannot keep the instance [{0}] of the service [{1}] alive, the heart beat failures are escalated", beatErr, instance.Addr, service)
			escalated = true
		default:
			// 已经升级过了，之后的连续失败降级为调试日志。
			// 降级而不是告警：故障本身已经由上面那条 Error 说过一次，
			// 反复告警只会把真正的新问题淹没在噪音里。
			log.DebugErrF("Cannot keep the instance [{0}] of the service [{1}] alive", beatErr, instance.Addr, service)
		}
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
		return errs.Wrap(err, "Cannot serialize the heart beat of the instance [{0}] of the service [{1}]", instance.Addr, service)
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
	// Nacos 的心跳接口只暴露 PUT，用 POST 打过去会得到 501。
	if _, err := r.request(ctx, http.MethodPut, "/nacos/v1/ns/instance/beat", q); err != nil {
		return errs.Wrap(err, "Cannot send the heart beat of the instance [{0}] of the service [{1}]", instance.Addr, service)
	}
	return nil
}

// registrationKey 返回已登记实例的键，格式为 "服务名@地址"。
// 带上地址是为了让同一个服务名的多个实例互不干扰。
func registrationKey(service, addr string) string {
	return service + "@" + addr
}

// splitInstanceAddr 把实例地址拆成主机与端口。
func splitInstanceAddr(addr string) (string, string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", errs.Wrap(err, "The instance address [{0}] is invalid", addr)
	}
	return host, port, nil
}

// poll 轮询实例列表。
func (r *nacosRegistry) poll(ctx context.Context, service string, ch chan<- []Instance) {
	defer close(ch)
	var last []Instance
	for {
		list, err := r.instances(ctx, service)
		if err != nil {
			log.WarnErrF("Failed to discover the instances of the service [{0}] from Nacos", err, service)
		} else if !sameInstances(last, list) {
			last = list
			select {
			case ch <- list:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.cfg.Interval):
		}
	}
}

// instances 查询一次实例列表。
func (r *nacosRegistry) instances(ctx context.Context, service string) ([]Instance, error) {
	token, err := r.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("serviceName", service)
	q.Set("groupName", r.cfg.Group)
	q.Set("healthyOnly", "false")
	if r.cfg.Namespace != "" {
		q.Set("namespaceId", r.cfg.Namespace)
	}
	if token != "" {
		q.Set("accessToken", token)
	}
	body, err := r.get(ctx, "/nacos/v1/ns/instance/list", q)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Hosts []struct {
			IP      string            `json:"ip"`
			Port    int               `json:"port"`
			Healthy bool              `json:"healthy"`
			Enabled bool              `json:"enabled"`
			Weight  float64           `json:"weight"`
			Meta    map[string]string `json:"metadata"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, errs.Wrap(err, "Cannot parse the instance list of the service [{0}]", service)
	}
	list := make([]Instance, 0, len(resp.Hosts))
	for _, h := range resp.Hosts {
		list = append(list, Instance{
			Addr:     net.JoinHostPort(h.IP, strconv.Itoa(h.Port)),
			Healthy:  h.Healthy && h.Enabled,
			Weight:   h.Weight,
			Metadata: h.Meta,
		})
	}
	return list, nil
}

// accessToken 返回访问令牌，过期时重新登录。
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
		return "", errs.Wrap(err, "Cannot log in to Nacos")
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
	// 提前刷新，避免令牌在请求途中过期。刷新时刻取「过期前 60 秒」与
	// 「过期前一半」中较早的那个：令牌的有效期短于 60 秒时，提前 60 秒
	// 刷新等于每次请求都重新登录，令牌在有效期内一次也用不上，
	// 白白多出一倍的请求。
	refresh := int64(60)
	if ttl/2 < refresh {
		refresh = ttl / 2
	}
	if refresh < 1 {
		refresh = 1
	}
	r.mu.Lock()
	r.token = resp.AccessToken
	r.tokenExpiry = time.Now().Add(time.Duration(ttl-refresh) * time.Second)
	r.mu.Unlock()
	return resp.AccessToken, nil
}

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

// post 发起一次 POST 请求。
func (r *nacosRegistry) post(ctx context.Context, path string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL()+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r.do(req)
}

// do 执行请求并读取响应体。
func (r *nacosRegistry) do(req *http.Request) ([]byte, error) {
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		// 错误里带上注册中心地址：多集群或 servers 配错时，只看路径无从
		// 判断打到了哪一个 Nacos。传输层错误（*url.Error）本来就带完整
		// URL，不用动。
		return nil, errs.New("The Nacos request [{0}] failed with the status [{1}]",
			req.URL.Host+req.URL.Path, resp.StatusCode)
	}
	return body, nil
}

// baseURL 返回 Nacos 的基地址。
func (r *nacosRegistry) baseURL() string {
	addr := r.cfg.Servers[0]
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		addr = "http://" + addr
	}
	return strings.TrimSuffix(addr, "/")
}

// sameInstances 判断两个实例列表是否相同。
func sameInstances(a, b []Instance) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Addr != b[i].Addr || a[i].Healthy != b[i].Healthy {
			return false
		}
	}
	return true
}
