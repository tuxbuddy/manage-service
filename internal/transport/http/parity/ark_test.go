package parity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// An active OIDC binding, not a matching username, defines a user. Exercise
// changing membership and inventory without recreating the session or service.
func TestArkAccess(t *testing.T) {
	h := newOIDCDisabledEnv(t)
	RegisterArkAccess(h)
	issuer, sub := "https://id.example.test", "42"
	cfg := &conf.GlobalConfig.Auth
	cfg.Cookie.Enabled = true
	cfg.OIDC = conf.AuthOIDCConfig{Enabled: true, IssuerURL: issuer, ClientID: "manage", ClientSecret: "sample", RedirectURL: "https://m.example.test/cb"}
	authsvc.ResetDefaultForTest()
	key := strings.Repeat("x", 40)
	t.Setenv("ARK_CONTEXT_SOURCE", "lab")
	t.Setenv("ARK_CONTEXT_TOKEN", strings.Repeat("y", 40))
	t.Setenv("ARK_ACCESS_TOKEN", key)
	d := db.GetDB()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u := model.User{Username: "alice", OIDCIssuer: &issuer, OIDCSub: &sub, Status: model.UserStatusActive}
	must(d.Create(&u).Error)
	a, b := model.Project{ID: 1, Name: "A", OwnerID: 9}, model.Project{ID: 2, Name: "B", OwnerID: 9}
	must(d.Create(&a).Error)
	must(d.Create(&b).Error)
	must(d.Create(&model.Cluster{ID: 3, Name: "A1", ProjectID: 1}).Error)
	must(d.Create(&model.Agent{ID: 4, AgentUUID: "uuid-a", ProjectID: 1, ClusterID: 3}).Error)
	must(d.Create(&model.Agent{ID: 5, AgentUUID: "uuid-b", ProjectID: 2}).Error)
	read := func(token, body string, status int) dao.ArkAccess {
		t.Helper()
		r := ut.PerformRequest(h.Engine, "POST", "/internal/v1/ark/access", &ut.Body{Body: strings.NewReader(body), Len: len(body)},
			ut.Header{Key: "Authorization", Value: "Bearer " + token}, ut.Header{Key: "Content-Type", Value: "application/json"})
		if r.Code != status {
			t.Fatalf("status %d want %d", r.Code, status)
		}
		var out dao.ArkAccess
		if status == 200 {
			must(json.Unmarshal(r.Body.Bytes(), &out))
		}
		return out
	}
	const data = `{"issuer":"https://id.example.test","subject":"42","source":"lab","project_id":"1"}`
	read("", data, 401)
	read(strings.Repeat("y", 40), data, 401)
	read(key, strings.Replace(data, "lab", "test", 1), 403)
	read(key, strings.Replace(data, "id.example", "another.example", 1), 403)
	read(key, strings.Replace(data, "}", `,"role":"admin"}`, 1), 400)
	if v := read(key, strings.Replace(data, "42", "alice", 1), 200); v.State != "unlinked" || len(v.Projects) != 0 {
		t.Fatal(v)
	}
	if v := read(key, data, 200); v.Global || len(v.Projects) != 0 || len(v.Hosts) != 0 {
		t.Fatal(v)
	}
	m := model.ProjectMember{ProjectID: 1, UserID: u.ID, Role: "member"}
	must(d.Create(&m).Error)
	for _, role := range []string{"member", "admin"} {
		must(d.Model(&m).Update("role", role).Error)
		v := read(key, data, 200)
		if v.Global || len(v.Projects) != 1 || v.Projects[0].Role != role || v.Selected != "1" || len(v.Hosts) != 1 || v.Hosts[0].UUID != "uuid-a" || len(v.Clusters) != 1 {
			t.Fatal(v)
		}
	}
	if v := read(key, strings.Replace(data, `"1"`, `"2"`, 1), 200); v.Selected != "" || len(v.Hosts) > 0 {
		t.Fatal(v)
	}
	if v := read(key, strings.Replace(data, "}", `,"overview":true}`, 1), 200); len(v.Hosts) > 0 || len(v.Clusters) > 0 {
		t.Fatal(v)
	}
	must(d.Model(&model.Agent{}).Where("id=?", 4).Update("project_id", 2).Error)
	if v := read(key, data, 200); len(v.Hosts) != 0 {
		t.Fatal(v)
	}
	must(d.Delete(&m).Error)
	if v := read(key, data, 200); len(v.Projects) != 0 {
		t.Fatal(v)
	}
	must(d.Model(&u).Update("is_super_admin", true).Error)
	if v := read(key, data, 200); !v.Global || len(v.Projects) != 2 || v.Projects[1].Role != "global" {
		t.Fatal(v)
	}
	must(d.Model(&u).Update("status", model.UserStatusDisabled).Error)
	if v := read(key, data, 200); v.Global || v.State != "disabled" || len(v.Projects) != 0 {
		t.Fatal(v)
	}
	t.Setenv("ARK_ACCESS_TOKEN", "")
	read(key, data, 401)
}
