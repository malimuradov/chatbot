package main

import (
	"reflect"
	"testing"
)

func TestRequireLoopbackStaysLoopbackOnly(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:18095", "localhost:18095", "[::1]:18095"} {
		if err := requireLoopback(addr); err != nil {
			t.Fatalf("requireLoopback(%q) = %v, want nil", addr, err)
		}
	}
	for _, addr := range []string{
		"0.0.0.0:18095",
		":18095",
		"192.168.1.3:18095",
		"100.65.247.117:18095",
		"example.com:18095",
		"not-an-address",
	} {
		if err := requireLoopback(addr); err == nil {
			t.Fatalf("requireLoopback(%q) = nil, want error", addr)
		}
	}
}

func TestManagerDoesNotManageLocalCatalog(t *testing.T) {
	m, err := newManager(t.TempDir())
	if err != nil {
		t.Fatalf("newManager: %v", err)
	}
	if want := []string{"chatbot", "bridge"}; !reflect.DeepEqual(m.order, want) {
		t.Fatalf("service order = %v, want %v", m.order, want)
	}
	if _, ok := m.services["catalog"]; ok {
		t.Fatal("catalog service must not be managed: local catalog is disabled in favor of Bazon")
	}
	if err := m.assertKnown("catalog", "start"); err == nil {
		t.Fatal("assertKnown accepted the removed catalog service")
	}
	if err := m.assertKnown("all", "restart"); err != nil {
		t.Fatalf("assertKnown(all, restart) = %v", err)
	}
}
