package rpc

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/wxy365/basal/errs"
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

// wildLisOf 创建一个监听通配地址的监听器，地址的主机部分是 0.0.0.0 或 [::]。
func wildLisOf(t *testing.T) net.Listener {
	t.Helper()
	lis, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return lis
}

// namedListener 包装真实的监听器，只把它对外报告的地址换成指定的主机名。
// 底层仍然是真实的 TCP 监听器，传输层没有被 mock。
//
// 约束：这个桩只保证 Addr().String() 可用，不保证 Addr() 的返回值能类型断言成
// *net.TCPAddr——它返回的是 namedAddr，不是 TCP 地址。因此调用方不能对它做
// 裸的类型断言（lis.Addr().(*net.TCPAddr) 会 panic），只能走逗号 ok 的形式。
// 如果将来 registryAddress 需要结构化地址（例如独立的端口号或 IP 类型），
// 应另开一个接缝，而不是在 Addr() 上做类型断言。
type namedListener struct {
	net.Listener
	addr net.Addr
}

// Addr 返回被包装的地址。
func (l *namedListener) Addr() net.Addr {
	return l.addr
}

// namedAddr 把主机名当作监听地址报告出来。真实监听器总是报告数字地址，
// 要覆盖「监听地址是主机名」这条路径，只能在报告地址这一层做文章。
type namedAddr struct {
	net.Addr
	host string
}

// String 返回带主机名的地址。
func (a namedAddr) String() string {
	return net.JoinHostPort(a.host, "1234")
}

// TestTheRegistryAddressUsesTheExplicitIP 验证显式配置的 IP 优先。
// 显式 IP 既盖过监听地址，也盖过出站地址探测。
func TestTheRegistryAddressUsesTheExplicitIP(t *testing.T) {
	cases := []struct {
		name string
		lis  func(t *testing.T) net.Listener
	}{
		{"the loopback address", lisOf},
		{"the wildcard address", wildLisOf},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lis := c.lis(t)
			defer lis.Close()
			srv := &Server{Name: "test", RegistryIP: "10.1.2.3"}
			// 显式 IP 已经够用，不该再探测出站地址。
			srv.outboundIP = func() (string, error) {
				t.Error("the outbound address must not be probed when the IP is explicit")
				return "", errors.New("the probe must not happen")
			}
			got, err := srv.registryAddress(lis)
			if err != nil {
				t.Fatalf("registryAddress: %v", err)
			}
			if got != "10.1.2.3" {
				t.Errorf("the address = %q, want 10.1.2.3", got)
			}
		})
	}
}

// TestTheRegistryAddressUsesTheListeningAddress 验证监听地址不是通配地址时直接使用。
func TestTheRegistryAddressUsesTheListeningAddress(t *testing.T) {
	lis := lisOf(t)
	defer lis.Close()
	srv := &Server{Name: "test"}
	// 监听地址已经可用，不该再探测出站地址。
	srv.outboundIP = func() (string, error) {
		t.Error("the outbound address must not be probed when the listening address is usable")
		return "", errors.New("the probe must not happen")
	}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got != "127.0.0.1" {
		t.Errorf("the address = %q, want 127.0.0.1", got)
	}
}

// TestTheRegistryAddressDetectsTheOutboundAddress 验证通配地址时探测出站地址。
// 探测走注入的接缝，不依赖本机的路由表，测试是稳定的。
func TestTheRegistryAddressDetectsTheOutboundAddress(t *testing.T) {
	lis := wildLisOf(t)
	defer lis.Close()
	srv := &Server{Name: "test"}
	srv.outboundIP = func() (string, error) {
		return "192.168.3.10", nil
	}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got != "192.168.3.10" {
		t.Errorf("the address = %q, want 192.168.3.10", got)
	}
}

// TestTheRegistryAddressProbesTheRealOutboundAddress 用真实的出站探测验证通配地址
// 监听时能拿到一个可用的登记地址。真实的探测依赖本机的路由表，受限网络里可能
// 失败，这时跳过而不是让测试失败。
func TestTheRegistryAddressProbesTheRealOutboundAddress(t *testing.T) {
	lis := wildLisOf(t)
	defer lis.Close()
	// 不注入接缝，走真实的 localOutboundIP。
	srv := &Server{Name: "test"}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Skipf("the outbound address cannot be detected on this host: %v", err)
	}
	if got == "" {
		t.Fatalf("the address is empty")
	}
	ip := net.ParseIP(got)
	if ip == nil {
		t.Fatalf("the address = %q is not an IP address", got)
	}
	if ip.IsUnspecified() {
		t.Fatalf("the address = %q is an unspecified address", got)
	}
}

// TestTheRegistryAddressRejectsTheHostname 验证监听地址是主机名时不会把主机名
// 当成登记地址，而是改用探测到的出站地址。主机名不是 IP，客户端拿到没法用。
func TestTheRegistryAddressRejectsTheHostname(t *testing.T) {
	lis := lisOf(t)
	defer lis.Close()
	named := &namedListener{Listener: lis, addr: namedAddr{Addr: lis.Addr(), host: "myhost"}}
	srv := &Server{Name: "test"}
	srv.outboundIP = func() (string, error) {
		return "192.168.3.10", nil
	}
	got, err := srv.registryAddress(named)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got == "myhost" {
		t.Fatalf("the address = %q, want the detected outbound address", got)
	}
	if got != "192.168.3.10" {
		t.Errorf("the address = %q, want 192.168.3.10", got)
	}
}

// TestTheRegistryAddressFailsWhenTheProbeFails 验证探测失败时返回错误，
// 而不是把通配地址或主机名当成登记地址交出去。
func TestTheRegistryAddressFailsWhenTheProbeFails(t *testing.T) {
	lis := wildLisOf(t)
	defer lis.Close()
	srv := &Server{Name: "test"}
	srv.outboundIP = func() (string, error) {
		return "", errors.New("there is no outbound route")
	}
	got, err := srv.registryAddress(lis)
	if err == nil {
		t.Fatalf("the address = %q, want an error", got)
	}
	var e *errs.Err
	if !errors.As(err, &e) {
		t.Fatalf("the error should be classified as an *errs.Err: %v", err)
	}
	// 错误要带上服务名与监听地址，排查时才知道是哪个服务端。
	if !strings.Contains(e.Message, "[test]") {
		t.Errorf("the message %q should mention the server name", e.Message)
	}
	if !strings.Contains(e.Message, lis.Addr().String()) {
		t.Errorf("the message %q should mention the listening address %q", e.Message, lis.Addr())
	}
}

// TestTheRegistryAddressFailsWhenTheProbeFailsForTheHostname 验证监听地址是主机名
// 且探测失败时返回错误，而不是把主机名当成登记地址交出去。
// 这是「探测失败就拿不到可登记的地址」这条契约在主机名场景下的表现。
func TestTheRegistryAddressFailsWhenTheProbeFailsForTheHostname(t *testing.T) {
	lis := lisOf(t)
	defer lis.Close()
	named := &namedListener{Listener: lis, addr: namedAddr{Addr: lis.Addr(), host: "myhost"}}
	srv := &Server{Name: "test"}
	srv.outboundIP = func() (string, error) {
		return "", errors.New("there is no outbound route")
	}
	got, err := srv.registryAddress(named)
	if err == nil {
		t.Fatalf("the address = %q, want an error", got)
	}
	// 拿不到地址时不能把主机名退回去交给调用方。
	if got != "" {
		t.Errorf("the address = %q, want an empty address", got)
	}
	var e *errs.Err
	if !errors.As(err, &e) {
		t.Fatalf("the error should be classified as an *errs.Err: %v", err)
	}
	// 错误要带上服务名与监听地址，排查时才知道是哪个服务端。
	if !strings.Contains(e.Message, "[test]") {
		t.Errorf("the message %q should mention the server name", e.Message)
	}
	if !strings.Contains(e.Message, named.Addr().String()) {
		t.Errorf("the message %q should mention the listening address %q", e.Message, named.Addr())
	}
}

// TestTheRegistryAddressRejectsTheUnusableOutboundAddress 验证探测出来的地址不可用时
// 返回错误，而不是把不可用的地址登记出去。某些路由与接口配置下探测会得到
// 0.0.0.0 之类的通配地址或空地址。
func TestTheRegistryAddressRejectsTheUnusableOutboundAddress(t *testing.T) {
	cases := []struct {
		name     string
		outbound string
	}{
		{"the wildcard address", "0.0.0.0"},
		{"the empty address", ""},
		{"the hostname", "myhost"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lis := wildLisOf(t)
			defer lis.Close()
			srv := &Server{Name: "test"}
			srv.outboundIP = func() (string, error) {
				return c.outbound, nil
			}
			got, err := srv.registryAddress(lis)
			if err == nil {
				t.Fatalf("the address = %q, want an error", got)
			}
			if got != "" {
				t.Errorf("the address = %q, want an empty address", got)
			}
			var e *errs.Err
			if !errors.As(err, &e) {
				t.Fatalf("the error should be classified as an *errs.Err: %v", err)
			}
		})
	}
}

// TestTheRegistryAddressRejectsTheUnusableProbedAddress 验证探测出来的链路本地地址
// 与组播地址被拒绝。链路本地地址不跨链路路由，组播地址不是单播目标，
// 两者登记出去客户端都连不上，表现出来就是「登记成功却静默不可用」。
func TestTheRegistryAddressRejectsTheUnusableProbedAddress(t *testing.T) {
	cases := []struct {
		name     string
		outbound string
	}{
		{"the link local address", "169.254.10.20"},
		{"the ipv6 link local address", "fe80::1"},
		{"the multicast address", "224.0.0.251"},
		{"the ipv6 multicast address", "ff02::fb"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lis := wildLisOf(t)
			defer lis.Close()
			srv := &Server{Name: "test"}
			srv.outboundIP = func() (string, error) {
				return c.outbound, nil
			}
			got, err := srv.registryAddress(lis)
			if err == nil {
				t.Fatalf("the address = %q, want an error", got)
			}
			if got != "" {
				t.Errorf("the address = %q, want an empty address", got)
			}
			var e *errs.Err
			if !errors.As(err, &e) {
				t.Fatalf("the error should be classified as an *errs.Err: %v", err)
			}
		})
	}
}

// TestTheRegistryAddressAcceptsTheLoopbackOutboundAddress 验证探测出来的回环地址
// 可以作为登记地址。客户端与服务端同机时回环地址就是正确的地址，
// 某些隔离的容器里到外网的路由也走回环，拒掉它只会让登记直接失败。
func TestTheRegistryAddressAcceptsTheLoopbackOutboundAddress(t *testing.T) {
	lis := wildLisOf(t)
	defer lis.Close()
	srv := &Server{Name: "test"}
	srv.outboundIP = func() (string, error) {
		return "127.0.0.1", nil
	}
	got, err := srv.registryAddress(lis)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got != "127.0.0.1" {
		t.Errorf("the address = %q, want 127.0.0.1", got)
	}
}

// TestTheRegistryAddressUsesTheLinkLocalListeningAddress 验证绑在链路本地地址上的
// 监听器被直接采用。规格第 5.2 节规定监听地址只要不是通配地址就直接用，
// 更严的判定只作用于探测出来的地址，不该牵连监听地址分支。
func TestTheRegistryAddressUsesTheLinkLocalListeningAddress(t *testing.T) {
	lis := lisOf(t)
	defer lis.Close()
	named := &namedListener{Listener: lis, addr: namedAddr{Addr: lis.Addr(), host: "169.254.10.20"}}
	srv := &Server{Name: "test"}
	// 监听地址已经可用，不该再探测出站地址。
	srv.outboundIP = func() (string, error) {
		t.Error("the outbound address must not be probed when the listening address is usable")
		return "", errors.New("the probe must not happen")
	}
	got, err := srv.registryAddress(named)
	if err != nil {
		t.Fatalf("registryAddress: %v", err)
	}
	if got != "169.254.10.20" {
		t.Errorf("the address = %q, want 169.254.10.20", got)
	}
}

// TestTheUsableRegistryHost 验证只有合法的 IP 才能作为登记地址。
// 通配地址、空地址与主机名都不可用。
func TestTheUsableRegistryHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"192.168.3.10", true},
		{"::1", true},
		{"0.0.0.0", false},
		{"::", false},
		{"", false},
		{"localhost", false},
		{"example.com", false},
	}
	for _, c := range cases {
		if got := usableRegistryHost(c.host); got != c.want {
			t.Errorf("usableRegistryHost(%q) = %v, want %v", c.host, got, c.want)
		}
	}
}

// TestTheUsableProbedRegistryHost 验证探测结果的判定比监听地址的判定更严：
// 链路本地地址与组播地址不可用，回环地址仍然可用。
func TestTheUsableProbedRegistryHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"192.168.3.10", true},
		// 回环地址是允许的：客户端与服务端同机时它就是正确的地址。
		{"127.0.0.1", true},
		{"::1", true},
		{"0.0.0.0", false},
		{"::", false},
		{"", false},
		{"localhost", false},
		{"example.com", false},
		// 链路本地地址不跨链路路由，登记出去客户端连不上。
		{"169.254.10.20", false},
		{"fe80::1", false},
		// 组播地址不是单播目标，登记出去客户端连不上。
		{"224.0.0.251", false},
		{"ff02::fb", false},
	}
	for _, c := range cases {
		if got := usableProbedRegistryHost(c.host); got != c.want {
			t.Errorf("usableProbedRegistryHost(%q) = %v, want %v", c.host, got, c.want)
		}
	}
}
