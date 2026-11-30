package server

import (
	"testing"
)

func TestConfigValidate(t *testing.T) {
	c := DefaultConfig()
	c.Storage.DataDir = t.TempDir()
	c.Server.Listen = "0.0.0.0:8787"
	if err := c.Validate(); err == nil {
		t.Fatal("局域网监听且没有 HTTPS 时应报错")
	}
	c.Server.AllowInsecureHTTP = true
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
