package hello_test

import (
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/examples/plugins/hello"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/plugin/plugintest"
)

func TestHelloPlugin(t *testing.T) {
	env := plugintest.New(t)
	if err := env.Install(hello.New()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := env.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, ok := env.Instance("hello"); !ok {
		t.Fatal("hello plugin instance missing")
	}

	if err := env.SendGroupMessage("group-1", "/hello Remilia"); err != nil {
		t.Fatalf("SendGroupMessage: %v", err)
	}
	env.AssertReply("hello, Remilia")

	env.Outbox().Reset()
	if err := env.SendPrivateMessage("private-1", "/hello"); err != nil {
		t.Fatalf("SendPrivateMessage: %v", err)
	}
	env.AssertReply("hello, world")

	if _, err := hello.New().Setup(&plugin.Context{}); err == nil || !strings.Contains(err.Error(), "engine is required") {
		t.Fatalf("Setup without engine err = %v, want engine is required", err)
	}
}
