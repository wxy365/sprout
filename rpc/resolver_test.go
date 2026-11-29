package rpc

import (
	"context"
	"testing"
)

// TestTheRegistrySupportsTheRegistration 验证注册中心契约覆盖登记与注销。
// 发现一侧由客户端的测试覆盖，这条测试只管登记与注销。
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
	// 登记与注销都要带上服务名与实例地址：注销用的键与登记用的键一致，
	// 注册中心才能把同一个实例摘掉。
	if names := reg.registeredServiceNames(); len(names) != 1 || names[0] != "demo.Greeter" {
		t.Errorf("the registered service names = %v, want [demo.Greeter]", names)
	}
	if names := reg.deregisteredServiceNames(); len(names) != 1 || names[0] != "demo.Greeter" {
		t.Errorf("the deregistered service names = %v, want [demo.Greeter]", names)
	}
	if addrs := reg.registeredInstances(); len(addrs) != 1 || addrs[0].Addr != inst.Addr {
		t.Errorf("the registered addresses = %v, want [%s]", addrs, inst.Addr)
	}
	if addrs := reg.deregisteredInstances(); len(addrs) != 1 || addrs[0].Addr != inst.Addr {
		t.Errorf("the deregistered addresses = %v, want [%s]", addrs, inst.Addr)
	}
}
