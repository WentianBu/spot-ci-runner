package gh

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

const (
	setPath    = "/tenant/_apis/runtime/runnerscalesets"
	runnerPath = "/tenant/_apis/distributedtask/pools/0/agents"
	pat        = "fake-test-pat"
	setJSON    = `{"id":17,"name":"spot","runnerGroupId":7}`
	setList    = `{"count":1,"value":[` + setJSON + `]}`
	secret     = "fake-sensitive-service-content"
)

func TestFindOrCreateScaleSet(t *testing.T) {
	for _, tc := range []struct {
		name       string
		first      string
		postStatus int
		wantErr    bool
	}{
		{name: "reuse", first: setList},
		{name: "create", postStatus: http.StatusOK},
		{name: "create conflict then reuse", postStatus: http.StatusConflict},
		{name: "ambiguous create then reuse", postStatus: http.StatusServiceUnavailable},
		{name: "wrong group", first: `{"count":1,"value":[{"id":17,"name":"spot","runnerGroupId":8}]}`, wantErr: true},
		{name: "lookup failure", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITHUB_TOKEN", "unused-default-token")
			t.Setenv("BUILD_POOL_PAT", pat)
			var lookups, creates atomic.Int32
			server := actionsServer(t, "/orgs/build", pat, nil, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == "/tenant/_apis/runtime/runnergroups":
					if r.URL.Query().Get("groupName") != "Builders" {
						t.Error("runner group query was not scoped")
					}
					writeResponse(w, http.StatusOK, `{"count":1,"value":[{"id":7,"name":"Builders"}]}`)
				case r.Method == http.MethodGet && r.URL.Path == setPath:
					if r.URL.Query().Get("runnerGroupId") != "7" || r.URL.Query().Get("name") != "spot" {
						t.Error("scale set query was not scoped")
					}
					switch {
					case lookups.Add(1) > 1:
						writeResponse(w, http.StatusOK, setList)
					case tc.first != "":
						writeResponse(w, http.StatusOK, tc.first)
					case tc.wantErr:
						writeResponse(w, http.StatusForbidden, `{"message":"`+secret+`"}`)
					default:
						writeResponse(w, http.StatusOK, `{"count":0,"value":[]}`)
					}
				case r.Method == http.MethodPost && r.URL.Path == setPath:
					creates.Add(1)
					var set scaleset.RunnerScaleSet
					if err := json.NewDecoder(r.Body).Decode(&set); err != nil {
						t.Error(err)
					}
					if set.Name != "spot" || set.RunnerGroupID != 7 || !set.RunnerSetting.DisableUpdate ||
						len(set.Labels) != 1 || set.Labels[0].Name != "spot" {
						t.Errorf("unexpected scale set settings: %+v", set)
					}
					writeResponse(w, tc.postStatus, setJSON)
				default:
					unexpected(t, w, r)
				}
			})
			cfg := Config{URL: server.URL + "/build", Group: "Builders", TokenEnv: "BUILD_POOL_PAT"}
			c, err := newClient(t.Context(), cfg, "spot", 5, scaleset.WithHTTPClient(server.Client()))
			if tc.wantErr {
				if err == nil || strings.Contains(err.Error(), secret) {
					t.Fatalf("expected sanitized failure, got %v", err)
				}
			} else if err != nil || c.scaleSetID != 17 {
				t.Fatalf("client scale set: %v, %v", c, err)
			}
			wantCreates := int32(0)
			if tc.postStatus != 0 {
				wantCreates = 1
			}
			if creates.Load() != wantCreates {
				t.Errorf("create attempts = %d, want %d", creates.Load(), wantCreates)
			}
		})
	}
}

func TestAppAuthenticationForRepository(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "unused-pat")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, privateKey, 0600); err != nil {
		t.Fatal(err)
	}
	var installationCalls atomic.Int32
	server := actionsServer(t, "/repos/team/project", "fake-installation-token", func(w http.ResponseWriter, r *http.Request) {
		installationCalls.Add(1)
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		var claims struct{ Iss string }
		if len(parts) == 3 {
			payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
			if err := json.Unmarshal(payload, &claims); err != nil {
				t.Error("invalid App JWT claims")
			}
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/app/installations/456/access_tokens" || claims.Iss != "123" {
			t.Error("incorrect App installation request or JWT issuer")
		}
		writeResponse(w, http.StatusCreated, `{"token":"fake-installation-token"}`)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != setPath || r.URL.Query().Get("runnerGroupId") != "1" {
			unexpected(t, w, r)
			return
		}
		writeResponse(w, http.StatusOK, `{"count":1,"value":[{"id":17,"name":"spot","runnerGroupId":1}]}`)
	})
	cfg := Config{URL: server.URL + "/team/project", AppID: 123, InstallationID: 456, PrivateKeyFile: keyFile}
	if _, err := newClient(t.Context(), cfg, "spot", 5, scaleset.WithHTTPClient(server.Client())); err != nil {
		t.Fatal(err)
	}
	if installationCalls.Load() != 1 {
		t.Errorf("expected one App installation exchange, got %d", installationCalls.Load())
	}
}

func TestConfigurationValidation(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("EMPTY_POOL_PAT", "")
	for _, tc := range []struct {
		name     string
		cfg      Config
		capacity int
		want     string
	}{
		{"credentials in URL", Config{URL: "https://user:" + secret + "@github.com/team"}, 1, "HTTPS"},
		{"unencrypted URL", Config{URL: "http://github.com/team"}, 1, "HTTPS"},
		{"API URL", Config{URL: "https://ghes.example/api/v3/team"}, 1, "HTTPS"},
		{"query", Config{URL: "https://github.com/team?key=" + secret}, 1, "HTTPS"},
		{"partial App configuration", Config{URL: "https://github.com/team", AppID: 123}, 1, "installation_id"},
		{"mixed authentication", Config{URL: "https://github.com/team", AppID: 123, TokenEnv: "EMPTY_POOL_PAT"}, 1, "choose token_env"},
		{"missing default PAT", Config{URL: "https://github.com/team"}, 1, "PAT"},
		{"missing selected PAT", Config{URL: "https://github.com/team", TokenEnv: "EMPTY_POOL_PAT"}, 1, "PAT"},
		{"negative capacity", Config{URL: "https://github.com/team"}, -1, "capacity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(t.Context(), tc.cfg, "spot", tc.capacity)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("expected %q and no secret in configuration error, got %v", tc.want, err)
			}
		})
	}
}

func TestJITAndRemove(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", pat)
	var deletes atomic.Int32
	c := defaultGroupClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == setPath+"/17/generatejitconfig":
			var settings scaleset.RunnerScaleSetJitRunnerSetting
			if err := json.NewDecoder(r.Body).Decode(&settings); err != nil || settings.Name != "worker" || settings.WorkFolder != "_work" {
				t.Error("unexpected JIT runner settings")
			}
			writeResponse(w, http.StatusOK, `{"encodedJITConfig":"`+secret+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == runnerPath:
			name := r.URL.Query().Get("agentName")
			if name == "missing" {
				writeResponse(w, http.StatusOK, `{"count":0,"value":[]}`)
				return
			}
			var id, scaleSetID int
			switch name {
			case "worker":
				id, scaleSetID = 19, 17
			case "already-gone":
				id, scaleSetID = 20, 17
			case "foreign":
				id, scaleSetID = 21, 18
			case "unknown":
				id, scaleSetID = 22, 0
			case "busy":
				id, scaleSetID = 23, 17
			default:
				unexpected(t, w, r)
				return
			}
			writeResponse(w, http.StatusOK, fmt.Sprintf(`{"count":1,"value":[{"id":%d,"name":%q,"runnerScaleSetId":%d}]}`, id, name, scaleSetID))
		case r.Method == http.MethodDelete && r.URL.Path == runnerPath+"/19":
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == runnerPath+"/20":
			deletes.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == runnerPath+"/23":
			deletes.Add(1)
			writeResponse(w, http.StatusBadRequest, `{"typeName":"JobStillRunningException","message":"`+secret+`"}`)
		default:
			unexpected(t, w, r)
		}
	})
	if data, err := c.JIT(t.Context(), "worker"); err != nil || data != secret {
		t.Fatalf("JIT did not return the encoded configuration: %v", err)
	}
	for _, name := range []string{"worker", "missing", "already-gone"} {
		if err := c.Remove(t.Context(), name); err != nil {
			t.Errorf("remove %s: %v", name, err)
		}
	}
	for _, name := range []string{"foreign", "unknown"} {
		if err := c.Remove(t.Context(), name); err == nil {
			t.Errorf("expected membership error removing %s", name)
		}
	}
	if err := c.Remove(t.Context(), "busy"); !errors.Is(err, scaleset.JobStillRunningError) || strings.Contains(err.Error(), secret) {
		t.Errorf("expected sanitized busy runner error, got %v", err)
	}
	if deletes.Load() != 3 {
		t.Errorf("delete calls = %d, want 3", deletes.Load())
	}
}

func defaultGroupClient(t *testing.T, actions http.HandlerFunc) *Client {
	t.Helper()
	server := actionsServer(t, "/orgs/build", pat, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == setPath {
			if r.URL.Query().Get("runnerGroupId") != "1" {
				t.Error("missing default group ID")
			}
			writeResponse(w, http.StatusOK, `{"count":1,"value":[{"id":17,"name":"spot","runnerGroupId":1}]}`)
			return
		}
		actions(w, r)
	})
	c, err := newClient(t.Context(), Config{URL: server.URL + "/build"}, "spot", 5, scaleset.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func actionsServer(t *testing.T, scope, registrationAuth string, installation, actions http.HandlerFunc) *httptest.Server {
	t.Helper()
	claims := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())
	adminToken := "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".test"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3" + scope + "/actions/runners/registration-token":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+registrationAuth {
				t.Error("incorrect runner registration-token request")
			}
			writeResponse(w, http.StatusCreated, `{"token":"fake-registration-token"}`)
		case "/api/v3/actions/runner-registration":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "RemoteAuth fake-registration-token" {
				t.Error("incorrect Actions admin exchange request")
			}
			writeResponse(w, http.StatusOK, fmt.Sprintf(`{"url":%q,"token":%q}`, "https://"+r.Host+"/tenant", adminToken))
		default:
			if strings.HasPrefix(r.URL.Path, "/api/v3/app/installations/") && installation != nil {
				installation(w, r)
				return
			}
			actions(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func writeResponse(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprint(w, body)
}

func unexpected(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	w.WriteHeader(http.StatusBadRequest)
}
