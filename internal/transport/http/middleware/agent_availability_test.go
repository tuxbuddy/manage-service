package middleware

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A DB failure must not tell an installed agent to replace its credentials.
// Use an uncached ID so that the full repository path is exercised.
func TestAgentTokenStoreUnavailable(t *testing.T) {
	prev := db.DB
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(); db.DB = prev })
	if err := db.GetDB().AutoMigrate(&model.Agent{}); err != nil {
		t.Fatal(err)
	}
	handler := RequireAgentAuth(agentapp.NewService(), "registered", true)
	call := func(path, token string, want, code int) {
		t.Helper()
		c := ut.CreateUtRequestContext("POST", "/api/v1/agents/791431/"+path, nil, ut.Header{Key: AgentTokenHeader, Value: token})
		handler(context.Background(), c)
		raw := c.Response.Body()
		var body struct {
			Code int `json:"code"`
		}
		if c.Response.StatusCode() != want || !c.IsAborted() || json.Unmarshal(raw, &body) != nil || body.Code != code {
			t.Fatalf("%s wanted abort %d/%d, got %d %s", path, want, code, c.Response.StatusCode(), raw)
		}
		for _, secret := range []string{"closed", "SELECT", "database", "fixture-secret"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("exposed server details: %s", raw)
			}
		}
	}
	call("heartbeat", "fixture-secret", 401, apperrors.CodeUnauthorized)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	call("heartbeat", "fixture-secret", 503, apperrors.CodeServiceUnavailable)
	call("metrics", "fixture-secret", 503, apperrors.CodeServiceUnavailable)
	call("metrics", "", 401, apperrors.CodeUnauthorized)
}
