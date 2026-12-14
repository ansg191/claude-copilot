package gitlabadmin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type testHookSecrets struct {
	secret  string
	deleted []int64
}

func (s *testHookSecrets) GetProjectWebhookSecret(context.Context, int64) (string, bool, error) {
	return s.secret, s.secret != "", nil
}

func (s *testHookSecrets) GetOrCreateProjectWebhookSecret(context.Context, int64) (string, error) {
	return s.secret, nil
}

func (s *testHookSecrets) DeleteProjectWebhookSecret(_ context.Context, projectID int64) error {
	s.deleted = append(s.deleted, projectID)
	return nil
}

func TestHookReconciliation(t *testing.T) {
	for _, tt := range []struct {
		name       string
		level      int
		existing   bool
		wantMethod string
	}{
		{"create for developer", 30, false, "POST"},
		{"update existing", 40, true, "PUT"},
		{"remove for reporter", 20, true, "DELETE"},
		{"no access and no hook", 0, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var method string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v4/users":
					fmt.Fprint(w, `[{"id":12,"username":"claude"}]`)
				case strings.HasSuffix(r.URL.Path, "/members/all/12"):
					if tt.level == 0 {
						http.Error(w, "not found", http.StatusNotFound)
					} else {
						fmt.Fprintf(w, `{"id":12,"state":"active","access_level":%d}`, tt.level)
					}
				case r.URL.Path == "/api/v4/projects/5/hooks" && r.Method == "GET":
					if r.URL.Query().Get("page") == "" {
						w.Header().Set("X-Next-Page", "2")
						fmt.Fprint(w, `[{"id":1,"url":"https://other.example/hook"}]`)
					} else if tt.existing {
						fmt.Fprint(w, `[{"id":2,"url":"https://bot.example/hook"}]`)
					} else {
						fmt.Fprint(w, `[]`)
					}
				default:
					method = r.Method
					if r.Method != "DELETE" {
						var body map[string]any
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						for _, key := range []string{"note_events", "confidential_note_events", "issues_events", "confidential_issues_events", "merge_requests_events"} {
							if body[key] != true {
								t.Errorf("%s = %v", key, body[key])
							}
						}
						if body["url"] != "https://bot.example/hook" || body["signing_token"] != "project-secret" || body["push_events"] != false {
							t.Errorf("unexpected hook options: %v", body)
						}
						if r.Method == "PUT" && body["token"] != "" || r.Method == "POST" && body["token"] != nil {
							t.Errorf("unexpected legacy token: %v", body["token"])
						}
						fmt.Fprint(w, `{}`)
					} else {
						if r.URL.Path != "/api/v4/projects/5/hooks/2" {
							t.Errorf("deleted wrong hook: %s", r.URL.Path)
						}
						w.WriteHeader(http.StatusNoContent)
					}
				}
			}))
			defer srv.Close()
			secrets := &testHookSecrets{secret: "project-secret"}
			manager := NewHookManager(makeClient(t, srv.URL, testAdminToken, "claude"), "https://bot.example/hook", secrets)
			if err := manager.ReconcileProject(context.Background(), 5); err != nil {
				t.Fatal(err)
			}
			if method != tt.wantMethod {
				t.Fatalf("method = %q, want %q", method, tt.wantMethod)
			}
			if tt.level < 30 && len(secrets.deleted) != 1 {
				t.Fatalf("deleted secrets = %v, want project 5", secrets.deleted)
			}
		})
	}
}

func TestReconcileGroupPagination(t *testing.T) {
	var projects []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v4/groups/6/projects":
			if r.URL.Query().Get("include_subgroups") != "true" || r.URL.Query().Get("with_shared") != "true" {
				t.Errorf("group options: %v", r.URL.Query())
			}
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("X-Next-Page", "2")
				fmt.Fprint(w, `[{"id":5}]`)
			} else {
				fmt.Fprint(w, `[{"id":7}]`)
			}
		case r.URL.Path == "/api/v4/users":
			fmt.Fprint(w, `[{"id":12,"username":"claude"}]`)
		case strings.Contains(r.URL.Path, "/members/all/12"):
			projects = append(projects, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/hooks"):
			fmt.Fprint(w, `[]`)
		default:
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	manager := NewHookManager(makeClient(t, srv.URL, testAdminToken, "claude"), "https://bot.example/hook", &testHookSecrets{secret: "secret"})
	if err := manager.ReconcileGroup(context.Background(), 6); err != nil {
		t.Fatal(err)
	}
	if strings.Join(projects, ",") != "/api/v4/projects/5/members/all/12,/api/v4/projects/7/members/all/12" {
		t.Fatalf("projects = %v", projects)
	}
}
