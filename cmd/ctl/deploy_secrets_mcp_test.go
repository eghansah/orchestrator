package main

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// An agent picks the image, so it may not mount a shared secret into it. The
// refusal comes before anything is sent: the client here is nil.
func TestMCPDeployRefusesGlobalSecret(t *testing.T) {
	tools := mcpTools(true)
	i := slices.IndexFunc(tools, func(t mcpTool) bool { return t.Name == "deploy_app" })
	_, err := tools[i].call(context.Background(), nil, mcpArgs{Compose: `
name: shop
services:
  web:
    image: nginx
    secrets: [KEY]
secrets:
  KEY: {external: true, x-orchestrator: {global: prod-key}}
`})
	if err == nil || !strings.Contains(err.Error(), "global") {
		t.Fatalf("err = %v", err)
	}
}
