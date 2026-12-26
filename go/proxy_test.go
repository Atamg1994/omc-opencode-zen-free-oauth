package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// serveOnce answers every connection of a local listener with handle.
func serveOnce(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); handle(conn) }()
		}
	}()
	return ln.Addr().String()
}

// connectProxy records each CONNECT and answers it with status; an accepted
// tunnel echoes.
func connectProxy(t *testing.T, status string) (string, chan *http.Request) {
	seen := make(chan *http.Request, 16)
	addr := serveOnce(t, func(conn net.Conn) {
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		seen <- req
		io.WriteString(conn, "HTTP/1.1 "+status+"\r\n\r\n")
		if strings.HasPrefix(status, "200") {
			io.Copy(conn, reader)
		}
	})
	return addr, seen
}

// assertConnect expects one CONNECT to OpenCode among those already answered.
func assertConnect(t *testing.T, seen chan *http.Request) {
	t.Helper()
	select {
	case req := <-seen:
		if req.Host != "opencode.ai:443" {
			t.Fatalf("proxy was asked for %q", req.Host)
		}
	default:
		t.Fatal("the proxy was not used")
	}
}

func assertEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
		t.Fatalf("tunnel answered %q, %v", got, err)
	}
}

func TestProxyOrder(t *testing.T) {
	setHostProxy("http://global:1")
	defer setHostProxy("")
	for name, tc := range map[string]struct {
		req  pluginapi.ExecutorRequest
		want string
	}{
		"credential metadata": {pluginapi.ExecutorRequest{AuthMetadata: map[string]any{"proxy_url": " http://own:1 "}, StorageJSON: []byte(`{"proxy_url":"http://stored:1"}`)}, "http://own:1"},
		"credential file":     {pluginapi.ExecutorRequest{StorageJSON: []byte(`{"proxy_url":"http://stored:1"}`)}, "http://stored:1"},
		"explicit direct":     {pluginapi.ExecutorRequest{AuthMetadata: map[string]any{"proxy_url": "direct"}}, "direct"},
		"global":              {pluginapi.ExecutorRequest{AuthMetadata: map[string]any{"proxy_url": ""}}, "http://global:1"},
	} {
		if got := effectiveProxy(credentialProxy(tc.req.AuthMetadata, tc.req.StorageJSON)); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestNoteHostFollowsGlobalProxy(t *testing.T) {
	previous := knownAuthDir()
	defer func() { setHostProxy(""); setAuthDir(previous) }()
	dir := t.TempDir()
	noteHost(pluginapi.HostConfigSummary{AuthDir: dir, ProxyURL: "http://global:1"})
	noteHost(pluginapi.HostConfigSummary{})
	if got := hostProxy(); got != "http://global:1" {
		t.Fatalf("an empty summary changed the proxy to %q", got)
	}
	noteHost(pluginapi.HostConfigSummary{AuthDir: dir})
	if got := hostProxy(); got != "" {
		t.Fatalf("a removed proxy is still used: %q", got)
	}
}

func TestDialThroughDirect(t *testing.T) {
	target := serveOnce(t, func(conn net.Conn) { io.Copy(conn, conn) })
	for _, setting := range []string{"", "direct", "None"} {
		conn, err := dialThrough(setting, target)
		if err != nil {
			t.Fatalf("%q: %v", setting, err)
		}
		assertEcho(t, conn)
	}
}

func TestDialThroughConnect(t *testing.T) {
	addr, seen := connectProxy(t, "200 Connection established")
	conn, err := dialThrough("http://user:p%40ss@"+addr, "opencode.ai:443")
	if err != nil {
		t.Fatal(err)
	}
	assertEcho(t, conn)
	req := <-seen
	if req.Method != http.MethodConnect || req.Host != "opencode.ai:443" {
		t.Fatalf("proxy saw %s %s", req.Method, req.Host)
	}
	if got := req.Header.Get("Proxy-Authorization"); got != "Basic dXNlcjpwQHNz" {
		t.Fatalf("Proxy-Authorization = %q", got)
	}
}

func TestDialThroughSOCKS5(t *testing.T) {
	seen := make(chan string, 1)
	addr := serveOnce(t, func(conn net.Conn) {
		head := make([]byte, 2)
		io.ReadFull(conn, head)
		io.ReadFull(conn, make([]byte, head[1]))
		conn.Write([]byte{5, 0})
		request := make([]byte, 5)
		io.ReadFull(conn, request)
		host := make([]byte, int(request[4])+2)
		io.ReadFull(conn, host)
		seen <- string(host[:len(host)-2])
		conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		io.Copy(conn, conn)
	})
	conn, err := dialThrough("socks5h://"+addr, "opencode.ai:443")
	if err != nil {
		t.Fatal(err)
	}
	assertEcho(t, conn)
	if host := <-seen; host != "opencode.ai" {
		t.Fatalf("proxy was asked for %q", host)
	}
}

func TestDialThroughNeverFallsBackToDirect(t *testing.T) {
	reached := make(chan struct{}, 4)
	target := serveOnce(t, func(net.Conn) { reached <- struct{}{} })
	refusing, _ := connectProxy(t, "407 Proxy Authentication Required")
	for _, setting := range []string{"http://user:secret@" + refusing, "ftp://user:secret@host:1", "http://user:secret@", "http://user:secret@[bad"} {
		conn, err := dialThrough(setting, target)
		if err == nil {
			conn.Close()
			t.Fatalf("%q connected", setting)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("error leaks the proxy password: %v", err)
		}
	}
	select {
	case <-reached:
		t.Fatal("the target was reached without the proxy")
	default:
	}
}

// Both chat paths have to reach Zen through the proxy they were given.
func TestZenChatUsesProxy(t *testing.T) {
	addr, seen := connectProxy(t, "403 Forbidden")
	req := pluginapi.HTTPRequest{Method: "POST", URL: zenChatBase + zenChatPath, Headers: http.Header{}}
	if _, err := (cpaSender{proxy: "http://" + addr}).Do(req); err == nil {
		t.Fatal("buffered chat ignored the proxy's refusal")
	}
	if _, err := openUpstreamStream(requestPlan{HTTP: req, Proxy: "http://" + addr}, ""); err == nil {
		t.Fatal("streamed chat ignored the proxy's refusal")
	}
	setHostProxy("http://" + addr)
	defer setHostProxy("")
	if _, err := (directSender{}).Do(req); err == nil {
		t.Fatal("background sign-in ignored the global proxy")
	}
	for range 3 {
		assertConnect(t, seen)
	}
}

func TestPlainRequestsUseCredentialProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, r.Method+" "+r.Header.Get("Authorization")+" "+string(body))
	}))
	defer server.Close()
	targets := make(chan string, 1)
	proxyAt := serveOnce(t, func(conn net.Conn) {
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		targets <- req.Host
		upstream, err := net.Dial("tcp", req.Host)
		if err != nil {
			return
		}
		defer upstream.Close()
		io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		go io.Copy(upstream, reader)
		io.Copy(conn, upstream)
	})
	resp, err := (cpaSender{proxy: "http://" + proxyAt}).Do(pluginapi.HTTPRequest{
		Method: "POST", URL: server.URL, Headers: http.Header{"Authorization": {"Bearer t"}}, Body: []byte("hello"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted || string(resp.Body) != "POST Bearer t hello" {
		t.Fatalf("answer = %d %q", resp.StatusCode, resp.Body)
	}
	if got, want := <-targets, strings.TrimPrefix(server.URL, "http://"); got != want {
		t.Fatalf("proxy was asked for %q, want %q", got, want)
	}
}

// Listing models and refreshing a token carry the credential too, so the
// dispatcher has to hand its proxy to them.
func TestDispatchHandsOverCredentialProxy(t *testing.T) {
	for method, storage := range map[string]string{
		"model.for_auth": `{"type":"opencode-zen-free-oauth","access":"access-token-for-test"}`,
		"auth.refresh":   `{"type":"opencode-zen-free-oauth","access":"access-token-for-test","refresh":"refresh-token-for-test","expires":1}`,
	} {
		t.Run(method, func(t *testing.T) {
			resetPluginState()
			defer resetPluginState()
			addr, seen := connectProxy(t, "403 Forbidden")
			raw, err := json.Marshal(map[string]any{
				"StorageJSON":      []byte(storage),
				"Metadata":         map[string]any{"proxy_url": "http://" + addr},
				"host_callback_id": "test",
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = handleMethod(method, raw)
			assertConnect(t, seen)
		})
	}
}
