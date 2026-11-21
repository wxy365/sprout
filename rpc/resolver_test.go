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
