package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"testing"
)

func TestTransactionalProjectInventory(t *testing.T) {
	identify := func(i Identity) Identity { return i }
	scope := func(p, agent, cluster, ref uint64) Scope {
		return Scope{ProjectID: p, Fetch: func(_ context.Context, path string) ([]byte, error) {
			u, _ := url.Parse(path)
			switch u.Path {
			case "/api/v1/projects":
				return fmt.Appendf(nil, `{"code":0,"data":{"page":1,"page_size":100,"total":1,"list":[{"id":%d,"name":"scope"}]}}`, p), nil
			case fmt.Sprintf("/api/v1/projects/%d/clusters", p):
				return fmt.Appendf(nil, `{"code":0,"data":{"list":[{"id":%d,"name":"test","project_id":%d}]}}`, cluster, p), nil
			case "/api/v1/agents":
				if u.Query().Get("project_id") != strconv.FormatUint(p, 10) {
					t.Fatal("project was not sent")
				}
				return fmt.Appendf(nil, `{"code":0,"data":{"page":1,"page_size":100,"total":1,"list":[{"id":%d,"project_id":%d,"cluster_id":%d}]}}`, agent, p, ref), nil
			}
			t.Fatal("unexpected route")
			return nil, ErrInvalid
		}}
	}
	first, second := scope(1, 11, 101, 101), scope(2, 12, 102, 102)
	got, err := Collect(t.Context(), []Scope{first, second}, identify)
	if err != nil || len(got.Projects) != 2 || len(got.Clusters) != 2 || len(got.Agents) != 2 || got.Agents[1].ID != 12 {
		t.Fatal(got, err)
	}
	for _, bad := range []Scope{first, scope(2, 11, 102, 102), scope(2, 12, 101, 101), scope(2, 12, 102, 101), {ProjectID: 4, Fetch: second.Fetch}, {ProjectID: 2, Fetch: fixture("{}")}} {
		result, err := Collect(t.Context(), []Scope{first, bad}, identify)
		if err == nil || result.Projects != nil || result.Agents != nil || result.Clusters != nil {
			t.Fatal("partial import", result, err)
		}
	}
	if _, err = Collect(t.Context(), []Scope{first, {}}, identify); !errors.Is(err, ErrQuery) {
		t.Fatal(err)
	}
}
