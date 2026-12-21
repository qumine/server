package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/backup"
	"github.com/qumine/server/console"
	"github.com/qumine/server/datadir"
)

type fakeAgent struct{ running bool }

func (*fakeAgent) Ready() bool { return false }

func (a *fakeAgent) Running() bool { return a.running }

func (*fakeAgent) Status() agentv1.Status {
	return agentv1.Status{State: agentv1.StateRunning, Players: agentv1.Players{Online: 2, Max: 10}}
}

type fakeConsole struct {
	mu       sync.Mutex
	commands []string
}

func (c *fakeConsole) Command(l string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.commands = append(c.commands, l)
	return nil
}

// fakeBackups fails every start and pause with err.
type fakeBackups struct{ err error }

func (b *fakeBackups) Start(context.Context, agentv1.BackupRequest) (agentv1.BackupOperation, error) {
	return agentv1.BackupOperation{}, b.err
}

func (b *fakeBackups) Get(string) (agentv1.BackupOperation, bool) {
	return agentv1.BackupOperation{}, false
}

func (b *fakeBackups) Pause(context.Context, agentv1.PauseRequest) (agentv1.PauseResponse, error) {
	return agentv1.PauseResponse{}, b.err
}

func (b *fakeBackups) Resume(context.Context, string) (agentv1.ResumeResponse, error) {
	return agentv1.ResumeResponse{Expired: true}, nil
}

const token = "s3cret-token"

type env struct {
	srv     *httptest.Server
	server  *Server
	data    string
	agent   *fakeAgent
	console *fakeConsole
	logs    *console.Buffer
	backups *fakeBackups
}

func newEnv(t *testing.T) *env {
	t.Helper()
	data := t.TempDir()
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("  "+token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := datadir.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dir.Close() })
	e := &env{data: data, agent: &fakeAgent{running: true}, console: &fakeConsole{}, logs: console.NewBuffer(100), backups: &fakeBackups{}}
	s := &Server{Token: NewTokenSource(tokFile), Data: dir, Agent: e.agent, Console: e.console, Logs: e.logs, Backups: e.backups}
	e.server, e.srv = s, httptest.NewTestServer(t, s.Handler())
	return e
}

type response struct {
	ContentLength int64
	StatusCode    int
	Header        http.Header
}

func (e *env) do(t *testing.T, method, path string, body io.Reader, token string) (response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://agent"+path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response{ContentLength: resp.ContentLength, StatusCode: resp.StatusCode, Header: resp.Header}, b
}

// raw sends a request line without client-side path cleaning and does not
// follow redirects.
func (e *env) raw(t *testing.T, method, rawPath, token string) int {
	t.Helper()
	req, _ := http.NewRequest(method, "http://agent", nil)
	req.URL.Opaque = rawPath
	req.Header.Set("Authorization", "Bearer "+token)
	client := *e.srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAuth(t *testing.T) {
	e := newEnv(t)
	for _, tok := range []string{"", "wrong"} {
		resp, body := e.do(t, "GET", "/v1/status", nil, tok)
		var apiErr agentv1.Error
		if resp.StatusCode != http.StatusUnauthorized || json.Unmarshal(body, &apiErr) != nil || apiErr.Message == "" {
			t.Errorf("token %q: %d %s", tok, resp.StatusCode, body)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "http://agent/v1/status", nil)
	req.Header.Set("Authorization", "Basic czNjcmV0LXRva2Vu")
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("basic auth accepted")
	}
	if resp, body := e.do(t, "GET", "/v1/status", nil, token); resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), `"online":2`) {
		t.Fatalf("status = %d %s", resp.StatusCode, body)
	}
	// The last one is refused by the path guard.
	for _, p := range []string{"GET /v1/logs", "POST /v1/console", "POST /v1/backups", "GET /v1/backups/x", "POST /v1/saves/pause", "POST /v1/saves/resume", "GET /v1/files/", "PUT /v1/files/a", "DELETE /v1/files/a", "GET /v1/files/a%2F..%2Fx"} {
		m, path, _ := strings.Cut(p, " ")
		if resp, _ := e.do(t, m, path, strings.NewReader("{}"), "nope"); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("%s without token: %d, WWW-Authenticate %q", p, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	// The probes need none.
	if resp, _ := e.do(t, "GET", "/healthz", nil, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("healthz = %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/readyz", nil, ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("readyz of an unready agent = %d", resp.StatusCode)
	}
}

func TestConsole(t *testing.T) {
	e := newEnv(t)
	var audit bytes.Buffer
	e.server.Log = slog.New(slog.NewTextHandler(&audit, nil))
	const command = `{"command":"say hi","future":true}`
	atLimit := command + strings.Repeat(" ", (8<<10)-len(command))
	if resp, _ := e.do(t, "POST", "/v1/console", strings.NewReader(atLimit), token); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("console = %d", resp.StatusCode)
	}
	for _, bad := range []string{`{"command":"/op me"}`, `{"command":"say a\nop me"}`, `{"command":"say \u2028op me"}`,
		`{"command":"` + strings.Repeat("a", 1025) + `"}`,
		command + " garbage", command + `{}`, atLimit + " ",
	} {
		if resp, _ := e.do(t, "POST", "/v1/console", strings.NewReader(bad), token); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%.40s: %d", bad, resp.StatusCode)
		}
	}
	if strings.Contains(audit.String(), "say hi") {
		t.Fatal("command body in agent log")
	}
	if got := strings.Join(e.console.commands, "|"); got != "say hi" {
		t.Errorf("commands = %q", got)
	}
	e.agent.running = false
	if resp, _ := e.do(t, "POST", "/v1/console", strings.NewReader(`{"command":"say hi"}`), token); resp.StatusCode != http.StatusConflict {
		t.Errorf("stopped server: %d", resp.StatusCode)
	}
}

func TestLogsFollow(t *testing.T) {
	e := newEnv(t)
	_, _ = e.logs.Write([]byte("old\nlast\n"))
	req, _ := http.NewRequest(http.MethodGet, "http://agent/v1/logs?tail=1&follow=true", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// The handler subscribed before it sent the headers.
	_, _ = e.logs.Write([]byte("new\n"))
	e.logs.Close()
	all, _ := io.ReadAll(resp.Body)
	if got := string(all); got != "last\nnew\n" {
		t.Errorf("follow = %q", got)
	}
}

func TestBackupErrors(t *testing.T) {
	e := newEnv(t)
	for err, want := range map[error]int{
		backup.ErrConflict:   409,
		backup.ErrNotRunning: 409, // also while stopping
		backup.ErrInvalid:    400,
		errors.New("disk"):   500,
	} {
		e.backups.err = err
		for _, path := range []string{"/v1/backups", "/v1/saves/pause"} {
			if resp, body := e.do(t, "POST", path, strings.NewReader(`{"id":"b"}`), token); resp.StatusCode != want {
				t.Errorf("%s %v: %d %s", path, err, resp.StatusCode, body)
			}
		}
	}
	e.backups.err = nil
	for path, want := range map[string]string{"/v1/saves/pause": `{"alreadyOff":false}`, "/v1/saves/resume": `{"expired":true}`} {
		if resp, body := e.do(t, "POST", path, strings.NewReader(`{"id":"b","maxSeconds":60}`), token); resp.StatusCode != http.StatusOK ||
			strings.TrimSpace(string(body)) != want {
			t.Errorf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	if resp, _ := e.do(t, "GET", "/v1/backups/nope", nil, token); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown = %d", resp.StatusCode)
	}
	// Without a server, the agent knows no pause.
	e = newEnv(t)
	e.server.Backups = nil
	if resp, body := e.do(t, "POST", "/v1/saves/resume", strings.NewReader(`{"id":"b"}`), token); resp.StatusCode != http.StatusOK ||
		strings.TrimSpace(string(body)) != `{"expired":true}` {
		t.Errorf("resume without a server: %d %s", resp.StatusCode, body)
	}
}
