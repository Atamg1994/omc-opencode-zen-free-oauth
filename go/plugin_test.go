package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type fakeSender struct {
	mu    sync.Mutex
	calls []pluginapi.HTTPRequest
	reply func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)
}

func (f *fakeSender) Do(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return f.reply(req)
}

func (f *fakeSender) last() pluginapi.HTTPRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSender) requests() []pluginapi.HTTPRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pluginapi.HTTPRequest(nil), f.calls...)
}

func jsonReply(status int, body string) pluginapi.HTTPResponse {
	return pluginapi.HTTPResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}
}

// decodedRequestBody reads an outgoing request body, gunzipping it when the
// gzip Content-Encoding OpenCode expects is set.
func decodedRequestBody(t *testing.T, req pluginapi.HTTPRequest) []byte {
	t.Helper()
	if !strings.EqualFold(strings.TrimSpace(req.Headers.Get("Content-Encoding")), "gzip") {
		return req.Body
	}
	reader, err := gzip.NewReader(bytes.NewReader(req.Body))
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	return raw
}

func testCredential() []byte {
	raw, _ := json.Marshal(credential{Type: "oauth", Access: "oc_test_access_token"})
	return raw
}

func testCredentialObject(t *testing.T) credential {
	t.Helper()
	var c credential
	if err := json.Unmarshal(testCredential(), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func writeTestAuthFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := configure([]byte("auth_file: " + strconv.Quote(path) + "\n")); err != nil {
		t.Fatal(err)
	}
	return path
}

// resetPluginState clears the caches one test's fixture would otherwise leak into
// the next.
func resetPluginState() {
	zen.mu.Lock()
	zen.known = bootstrapChatModels()
	zen.protocols = cloneStrings(bootstrapProtocols)
	zen.catalog = map[string]catalogModel{}
	zen.providerNPM = sdkChat
	zen.listed = false
	zen.stored = false
	zen.listedAt = time.Time{}
	zen.attempted = time.Time{}
	zen.version = defaultOpenCodeVersion
	zen.versionAt = time.Time{}
	zen.versionFlight = nil
	zen.mu.Unlock()
	sessionMu.Lock()
	sessions = map[string]string{}
	sessionMu.Unlock()
	traceMu.Lock()
	traces = map[string]string{}
	traceMu.Unlock()
	gateMu.Lock()
	gates = map[string]*credentialGate{}
	gateMu.Unlock()
	idMu.Lock()
	lastStamp = 0
	idCounter = 0
	idMu.Unlock()
	authDirState.Lock()
	authDirState.dir = ""
	authDirState.Unlock()
	storeMu.Lock()
	storeLoaded = false
	storeMu.Unlock()
	refreshMu.Lock()
	refreshedMemo = map[string]credential{}
	refreshMu.Unlock()
	deviceFlowsMu.Lock()
	deviceFlows = map[string]*deviceFlow{}
	deviceFlowsMu.Unlock()
	_ = configure(nil)
	// Keep tests from reading a real OpenCode auth.json on the machine running
	// them; a test that needs a local file configures auth_file itself.
	configMu.Lock()
	currentConfig.AuthFile = filepath.Join(os.TempDir(), "omc-opencode-zen-free-oauth-test-missing-auth.json")
	configMu.Unlock()
}

// discoveryReply answers the four documents model discovery reads, with the
// fixtures a test gives it.
type discoveryReply struct {
	version       string
	listing       string
	catalog       string
	listingStatus int
	chat          func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)
}

func (d discoveryReply) sender() *fakeSender {
	return &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasPrefix(req.URL, versionURL):
			return jsonReply(200, `{"version":"`+firstNonEmpty(d.version, defaultOpenCodeVersion)+`"}`), nil
		case strings.HasSuffix(req.URL, "/inference/v1/models"):
			status := d.listingStatus
			if status == 0 {
				status = 200
			}
			return jsonReply(status, d.listing), nil
		case req.URL == catalogURL:
			return jsonReply(200, d.catalog), nil
		case d.chat != nil:
			return d.chat(req)
		default:
			return jsonReply(404, `{"error":{"message":"unexpected URL `+req.URL+`"}}`), nil
		}
	}}
}

const testCatalog = `{"opencode":{"npm":"@ai-sdk/openai-compatible","models":{
  "big-pickle":{"name":"Big Pickle","cost":{"input":0,"output":0},"limit":{"context":200000,"output":32000},
    "modalities":{"input":["text"],"output":["text"]},"reasoning":true,"tool_call":true,
    "reasoning_options":[{"type":"effort","values":["low","high"]}],
    "provider":{"npm":"@ai-sdk/openai-compatible"}},
  "space-bunny-free":{"name":"Space Bunny Free","cost":{"input":0,"output":0},"limit":{"context":1048576,"output":524288},
    "provider":{"npm":"@ai-sdk/openai-compatible"}},
  "muse-spark-1.3-contributor-free":{"name":"Muse Spark","cost":{"input":0,"output":0},
    "limit":{"context":1048576,"output":131072},"provider":{"npm":"@ai-sdk/openai"},"reasoning":true},
  "paid-model":{"name":"Paid","cost":{"input":1,"output":2},"limit":{"context":128000,"output":4096}},
  "retired-free":{"name":"Retired","cost":{"input":0,"output":0},"status":"deprecated"}
}}}`

const testListing = `{"data":[
  {"id":"big-pickle"},
  {"id":"space-bunny-free"},
  {"id":"muse-spark-1.3-contributor-free"},
  {"id":"paid-model"},
  {"id":"retired-free"},
  {"id":"brand-new-free"}
]}`

func testDiscovery() discoveryReply {
	return discoveryReply{listing: testListing, catalog: testCatalog}
}

func TestStartLoginReadsThePersonalOAuthToken(t *testing.T) {
	resetPluginState()
	writeTestAuthFile(t, `{"opencode":{"type":"oauth","access":"oc_personal_access","refresh":"oc_personal_refresh","expires":4102444800000}}`)
	start, err := startLogin(pluginapi.AuthLoginStartRequest{Provider: credentialProvider})
	if err != nil {
		t.Fatal(err)
	}
	if start.Provider != credentialProvider || start.URL != signInPageURL {
		t.Fatalf("start = %+v", start)
	}
	if !strings.HasPrefix(start.State, loginStatePrefix) || len(start.State) > 128 {
		t.Fatalf("state = %q", start.State)
	}
	if !start.ExpiresAt.After(time.Now()) {
		t.Fatalf("expiry = %v", start.ExpiresAt)
	}
	if _, ok := parseLoginState(start.State, time.Now()); !ok {
		t.Fatal("the state the plugin minted did not parse")
	}
	poll, err := pollLogin(pluginapi.AuthLoginPollRequest{State: start.State})
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusSuccess || poll.Auth.Provider != credentialProvider {
		t.Fatalf("poll = %+v", poll)
	}
	if poll.Auth.Label != authLabel {
		t.Fatalf("auth = %+v", poll.Auth)
	}
	var c credential
	if err := json.Unmarshal(poll.Auth.StorageJSON, &c); err != nil {
		t.Fatal(err)
	}
	if c.Access != "oc_personal_access" || c.Refresh != "oc_personal_refresh" {
		t.Fatalf("credential = %+v", c)
	}
	if poll.Auth.ID != authIDFor(c) || poll.Auth.FileName != authIDFor(c) {
		t.Fatalf("auth id = %+v", poll.Auth)
	}
	// A panel that polls again still receives the same personal credential.
	again, err := pollLogin(pluginapi.AuthLoginPollRequest{State: start.State})
	if err != nil || again.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("second poll = %+v, %v", again, err)
	}
}

func TestDeviceFlowSignsInWithoutOpenCode(t *testing.T) {
	resetPluginState()
	tokenCalls := 0
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasPrefix(req.URL, versionURL):
			return jsonReply(404, `{}`), nil
		case req.URL == deviceCodeEndpoint:
			if req.Method != http.MethodPost || !strings.Contains(string(req.Body), `"client_id":"opencode-desktop"`) ||
				!strings.Contains(string(req.Body), `"supports_org_scope":true`) {
				t.Fatalf("device code request = %+v body=%s", req, req.Body)
			}
			return jsonReply(200, `{"device_code":"dev-123","user_code":"ABCD-EFGH","verification_uri":"/console/device","verification_uri_complete":"/console/device?user_code=ABCD-EFGH&client_id=opencode-desktop","interval":1,"expires_in":600}`), nil
		case req.URL == deviceTokenEndpoint:
			tokenCalls++
			if !strings.Contains(string(req.Body), `"device_code":"dev-123"`) ||
				!strings.Contains(string(req.Body), `"grant_type":"urn:ietf:params:oauth:grant-type:device_code"`) {
				t.Fatalf("device token body = %s", req.Body)
			}
			if tokenCalls == 1 {
				return jsonReply(400, `{"error":"authorization_pending"}`), nil
			}
			return jsonReply(200, `{"access_token":"st_device_access","refresh_token":"rt_device_refresh","expires_in":3600}`), nil
		case req.URL == consoleBaseURL+"/api/user":
			if req.Headers.Get("Authorization") != "Bearer st_device_access" {
				t.Fatalf("user request headers = %v", req.Headers)
			}
			return jsonReply(200, `{"email":"user@example.com"}`), nil
		default:
			return jsonReply(404, `{}`), nil
		}
	}}
	start, err := startLoginWithSender(pluginapi.AuthLoginStartRequest{Provider: credentialProvider}, sender)
	if err != nil {
		t.Fatal(err)
	}
	const wantURL = "https://opencode.ai/console/device?user_code=ABCD-EFGH&client_id=opencode-desktop"
	if start.URL != wantURL || start.Metadata["user_code"] != "ABCD-EFGH" {
		t.Fatalf("start = %+v", start)
	}
	first, err := pollLoginWithSender(pluginapi.AuthLoginPollRequest{State: start.State}, sender)
	if err != nil || first.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("first poll = %+v, %v", first, err)
	}
	second, err := pollLoginWithSender(pluginapi.AuthLoginPollRequest{State: start.State}, sender)
	if err != nil || second.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("second poll = %+v, %v", second, err)
	}
	var c credential
	if err := json.Unmarshal(second.Auth.StorageJSON, &c); err != nil {
		t.Fatal(err)
	}
	if c.Access != "st_device_access" || c.Refresh != "rt_device_refresh" || c.Expires <= time.Now().UnixMilli() {
		t.Fatalf("credential = %+v", c)
	}
	if second.Auth.Metadata["email"] != "user@example.com" || second.Auth.ID != authIDFor(c) {
		t.Fatalf("auth = %+v", second.Auth)
	}
	if second.Auth.ID != "opencode-zen-oauth-user@example.com.json" || second.Auth.Label != "user@example.com" {
		t.Fatalf("auth identity = %+v", second.Auth)
	}
}

func TestWatchDeviceFlowCompletesWithoutPanel(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	setAuthDir(dir)
	calls := 0
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch req.URL {
		case deviceTokenEndpoint:
			calls++
			if calls == 1 {
				return jsonReply(400, `{"error":"authorization_pending"}`), nil
			}
			return jsonReply(200, `{"access_token":"st_background","refresh_token":"rt_background","expires_in":3600}`), nil
		case consoleBaseURL + "/api/user":
			return jsonReply(200, `{"email":"bg@example.com"}`), nil
		default:
			return jsonReply(404, `{}`), nil
		}
	}}
	expires := time.Now().Add(time.Minute)
	state := loginState(expires, make([]byte, 16))
	flow := &deviceFlow{
		deviceCode:      "dev-bg",
		userCode:        "WXYZ-1234",
		verificationURL: "https://opencode.ai/console/device?user_code=WXYZ-1234",
		interval:        5 * time.Millisecond,
		deadline:        expires,
	}
	deviceFlowsMu.Lock()
	deviceFlows[state] = flow
	deviceFlowsMu.Unlock()

	done := make(chan struct{})
	go func() {
		watchDeviceFlow(state, flow, sender)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("background watcher did not finish the device flow")
	}

	path := filepath.Join(dir, "opencode-zen-oauth-bg@example.com.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("credential file: %v", err)
	}
	var saved struct {
		Type          string `json:"type"`
		OAuthProvider string `json:"oauth_provider"`
		Access        string `json:"access"`
		Refresh       string `json:"refresh"`
		Email         string `json:"email"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Type != credentialProvider || saved.OAuthProvider != credentialProvider ||
		saved.Email != "bg@example.com" || saved.Access != "st_background" || saved.Refresh != "rt_background" {
		t.Fatalf("saved file = %+v", saved)
	}
	poll, err := pollLoginWithSender(pluginapi.AuthLoginPollRequest{State: state}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusSuccess || poll.Auth.ID != "opencode-zen-oauth-bg@example.com.json" || poll.Auth.Label != "bg@example.com" {
		t.Fatalf("late poll = %+v", poll)
	}
}

func TestPollLoginWaitsForALocalToken(t *testing.T) {
	resetPluginState()
	start, err := startLogin(pluginapi.AuthLoginStartRequest{Provider: credentialProvider})
	if err != nil {
		t.Fatal(err)
	}
	poll, err := pollLogin(pluginapi.AuthLoginPollRequest{State: start.State})
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("poll without a token = %+v", poll)
	}
}

func TestStartLoginRejectsAnUnknownEntry(t *testing.T) {
	resetPluginState()
	_, err := startLogin(pluginapi.AuthLoginStartRequest{Provider: "workbuddy"})
	if err == nil || !strings.Contains(err.Error(), "unknown login entry") {
		t.Fatalf("err = %v", err)
	}
}

func TestPollLoginRejectsAStateItDidNotMint(t *testing.T) {
	resetPluginState()
	poll, err := pollLogin(pluginapi.AuthLoginPollRequest{State: "forged-state"})
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusError || !strings.Contains(poll.Message, "sign-in expired") {
		t.Fatalf("poll = %+v", poll)
	}
	expired := loginState(time.Now().Add(-time.Minute), make([]byte, 16))
	poll, _ = pollLogin(pluginapi.AuthLoginPollRequest{State: expired})
	if poll.Status != pluginapi.AuthLoginStatusError {
		t.Fatalf("expired poll = %+v", poll)
	}
}

func TestRefreshKeepsThePersonalCredential(t *testing.T) {
	resetPluginState()
	cred := testCredentialObject(t)
	resp, err := refreshCredential(pluginapi.AuthRefreshRequest{AuthID: authIDFor(cred), StorageJSON: testCredential()})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Auth.ID != authIDFor(cred) || resp.Auth.Provider != credentialProvider || resp.NextRefreshAfter.IsZero() {
		t.Fatalf("refresh = %+v", resp)
	}
	var c credential
	if json.Unmarshal(resp.Auth.StorageJSON, &c) != nil || c.Access != cred.Access {
		t.Fatalf("credential = %+v", c)
	}
	// A personal token is accepted; only an empty or legacy public key without
	// a local auth file is refused.
	_, err = refreshCredential(pluginapi.AuthRefreshRequest{AuthID: "id", StorageJSON: []byte(`{"access":""}`)})
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("err = %#v", err)
	}
}

// A refresh replaces the auth record CPA persists, and its merge treats a field
// the refresh omits as deleted. The host-managed metadata must therefore
// survive a refresh, or the note (and every other management field) disappears
// from the credential.
func TestRefreshPreservesManagementFields(t *testing.T) {
	resetPluginState()
	metadata := map[string]any{
		"note":            "work account",
		"prefix":          "o",
		"priority":        7,
		"weight":          3,
		"proxy_url":       "http://proxy.test:8080",
		"disable_cooling": true,
		"websockets":      false,
		"using_api":       true,
		"expired":         "2030-01-01T00:00:00Z",
		"request_retry":   2,
		"headers":         map[string]any{"X-Test": "1"},
		"excluded_models": []any{"m1"},
		"model_aliases":   []any{map[string]any{"name": "m", "alias": "a"}},
	}
	resp, err := refreshCredential(pluginapi.AuthRefreshRequest{AuthID: "opencode-zen-test.json", StorageJSON: testCredential(), Metadata: metadata})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range metadata {
		if got := resp.Auth.Metadata[key]; !reflect.DeepEqual(got, want) {
			t.Fatalf("metadata[%q] = %#v, want %#v", key, got, want)
		}
	}
	if got := resp.Auth.Metadata["type"]; got != credentialProvider {
		t.Fatalf("type = %#v", got)
	}
	if _, ok := resp.Auth.Metadata["access"]; ok {
		t.Fatal("refresh echoed the credential into metadata")
	}
}

func TestModelsComeFromTheLiveList(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "big-pickle,brand-new-free,space-bunny-free" {
		t.Fatalf("models = %v", ids)
	}
	big := out.Models[0]
	if big.ContextLength != 200000 || big.OutputTokenLimit != 32000 || big.Thinking == nil {
		t.Fatalf("big-pickle = %+v", big)
	}
	if strings.Join(big.Thinking.Levels, ",") != "low,high" {
		t.Fatalf("levels = %v", big.Thinking.Levels)
	}
	// A model Zen lists as free that neither the catalog nor the docs describe
	// is offered on chat, as OpenCode asks a model with no package of its own.
	fresh := out.Models[1]
	if fresh.ContextLength != 32768 || fresh.OutputTokenLimit != 4096 {
		t.Fatalf("brand-new-free = %+v", fresh)
	}
	listing := sender.requests()[1]
	if listing.Headers.Get("User-Agent") != "opencode/latest/"+defaultOpenCodeVersion+"/desktop" ||
		listing.Headers.Get("Authorization") != "Bearer oc_test_access_token" ||
		listing.Headers.Get("X-Opencode-Client") != "desktop" ||
		listing.Headers.Get("Accept") != "*/*" ||
		!strings.HasPrefix(listing.Headers.Get("X-Opencode-Session"), "ses_") ||
		len(listing.Headers.Get("X-Opencode-Session")) != len("ses_")+26 {
		t.Fatalf("listing headers = %v", listing.Headers)
	}
}

func TestTheLiveListCarriesTheMetadata(t *testing.T) {
	resetPluginState()
	listing := `{"object":"list","data":[
	  {"id":"rich-free","name":"Rich Free","type":"chat","release_date":"2026-11-01",
	   "limit":{"context":500000,"input":400000,"output":64000},
	   "modalities":{"input":["text","image/png","video/mp4"],"output":["text"]},
	   "capabilities":{"tools":{"supported":true},"reasoning":{"supported":true,"effort":["low","high"]}},
	   "cost":{"text":{"input":{"price":0},"output":{"price":0}}},
	   "api":{"chat-completions":{"base_url":"https://opencode.ai/inference/openai/v1"}}},
	  {"id":"rich-responses-free","name":"Rich Responses","type":"chat",
	   "cost":{"text":{"input":{"price":0},"output":{"price":0}}},"api":{"responses":{}}},
	  {"id":"rich-paid","name":"Paid","type":"chat",
	   "cost":{"text":{"input":{"price":1},"output":{"price":2}}},"api":{"chat-completions":{}}}
	]}`
	sender := discoveryReply{listing: listing}.sender()
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "rich-free" {
		t.Fatalf("models = %v", ids)
	}
	m := out.Models[0]
	if m.Name != "Rich Free" || m.ContextLength != 500000 || m.InputTokenLimit != 400000 || m.OutputTokenLimit != 64000 {
		t.Fatalf("model = %+v", m)
	}
	// A listing that describes its models itself does not ask the catalog or the
	// docs: only the version and the list were read.
	if calls := len(sender.requests()); calls != 2 {
		t.Fatalf("discovery made %d requests, want version + list", calls)
	}
	if strings.Join(m.SupportedInputModalities, ",") != "text,image,video" {
		t.Fatalf("modalities = %v", m.SupportedInputModalities)
	}
	if m.Thinking == nil || strings.Join(m.Thinking.Levels, ",") != "low,high" {
		t.Fatalf("thinking = %+v", m.Thinking)
	}
}

func TestTheLastGoodListOutlivesTheProcess(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	setAuthDir(dir)
	defer setAuthDir("")
	sender := testDiscovery().sender()
	if _, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, modelsFileName)); err != nil {
		t.Fatalf("the list was not persisted: %v", err)
	}
	// Forget everything the process holds, as a restart would, and make Zen's
	// list unreadable. The stored list is what answers, not the bootstrap.
	zen.mu.Lock()
	zen.known = bootstrapChatModels()
	zen.listed = false
	zen.stored = false
	zen.listedAt = time.Time{}
	zen.attempted = time.Time{}
	zen.mu.Unlock()
	storeMu.Lock()
	storeLoaded = false
	storeMu.Unlock()
	failed := discoveryReply{listingStatus: 503}.sender()
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, failed)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "big-pickle,brand-new-free,space-bunny-free" {
		t.Fatalf("models after a restart = %v", ids)
	}
}

func TestModelsKeepTheLastListWhenZenCannotBeRead(t *testing.T) {
	resetPluginState()
	reply := testDiscovery()
	sender := reply.sender()
	if _, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender); err != nil {
		t.Fatal(err)
	}
	// A failed listing keeps the last good list instead of the bootstrap one.
	reply.listingStatus = 500
	failed := reply.sender()
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, failed)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "big-pickle,brand-new-free,space-bunny-free" {
		t.Fatalf("models after a failed listing = %v", ids)
	}
}

func TestModelsFallBackToTheShippedList(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	sender.reply = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/inference/v1/models") {
			return jsonReply(503, `{"error":{"message":"down"}}`), nil
		}
		if strings.HasPrefix(req.URL, versionURL) {
			return jsonReply(200, `{"version":"2.6.7"}`), nil
		}
		return jsonReply(200, `{}`), nil
	}
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Models) != len(bootstrapCatalogue) {
		t.Fatalf("models = %d", len(out.Models))
	}
}

func TestModelsApplyTheContextFloor(t *testing.T) {
	resetPluginState()
	catalog := `{"opencode":{"models":{"deepseek-v4.1-flash-free":{"name":"DeepSeek","cost":{"input":0,"output":0},"limit":{"context":200000,"output":32000}}}}}`
	sender := discoveryReply{
		listing: `{"data":[{"id":"deepseek-v4.1-flash-free"}]}`,
		catalog: catalog,
	}.sender()
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Models) != 1 || out.Models[0].ContextLength != 258624 {
		t.Fatalf("models = %+v", out.Models)
	}
}

func TestAStoredListOutranksTheShippedBootstrap(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	setAuthDir(dir)
	defer setAuthDir("")
	live := discoveryReply{listing: `{"data":[{"id":"beam-free","cost":{"text":{"input":{"price":0},"output":{"price":0}}},"api":{"chat-completions":{}}}]}`}
	if _, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, live.sender()); err != nil {
		t.Fatal(err)
	}
	// A restart, then Zen cannot be read. The stored list is the only one this
	// process knows; a bootstrap model it left out is not free now.
	zen.mu.Lock()
	zen.known = bootstrapChatModels()
	zen.listed = false
	zen.stored = false
	zen.listedAt = time.Time{}
	zen.attempted = time.Time{}
	zen.mu.Unlock()
	storeMu.Lock()
	storeLoaded = false
	storeMu.Unlock()
	failed := discoveryReply{listingStatus: 503}.sender()
	if _, ok := findModel(failed, "beam-free", "oc_test_access_token"); !ok {
		t.Fatal("the stored model was not found")
	}
	if _, ok := findModel(failed, "big-pickle", "oc_test_access_token"); ok {
		t.Fatal("a bootstrap model the stored list left out was served")
	}
}

func TestExcludedModelsAreNeverAdvertised(t *testing.T) {
	resetPluginState()
	if err := configure([]byte("exclude_models: [big-pickle, \"Space-Bunny-Free\"]\n")); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = configure(nil) }()
	sender := testDiscovery().sender()
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential()}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "brand-new-free" {
		t.Fatalf("models = %v", ids)
	}
	body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err = execute(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != "unknown_model" {
		t.Fatalf("err = %#v", err)
	}
}

func TestAnExcludeEntryThatIsNotAModelIdIsRefused(t *testing.T) {
	resetPluginState()
	defer func() { _ = configure(nil) }()
	for _, raw := range []string{
		"exclude_models: [\"not a model id\"]\n",
		"exclude_models: [\"big-pickle/../x\"]\n",
	} {
		if err := configure([]byte(raw)); err == nil {
			t.Fatalf("%q was accepted", raw)
		}
	}
}

func TestPrepareRequestSendsOpenCodesIdentity(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	body, _ := json.Marshal(map[string]any{
		"model":    "big-pickle",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	plan, err := prepareRequest(pluginapi.ExecutorRequest{
		AuthID:      authIDFor(testCredentialObject(t)),
		Model:       "big-pickle",
		Payload:     body,
		StorageJSON: testCredential(),
		Headers:     http.Header{"X-Session-Id": {"sess-1"}},
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	h := plan.HTTP.Headers
	if h.Get("Authorization") != "Bearer oc_test_access_token" || h.Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", h)
	}
	if h.Get("User-Agent") != "opencode/latest/2.6.7/desktop" || h.Get("X-Opencode-Client") != "desktop" {
		t.Fatalf("identity headers = %v", h)
	}
	if h.Get("Accept") != "*/*" {
		t.Fatalf("accept = %q", h.Get("Accept"))
	}
	session := h.Get("X-Opencode-Session")
	if !strings.HasPrefix(session, "ses_") || len(session) != len("ses_")+26 || !realSessionID(session) {
		t.Fatalf("session header = %q", session)
	}
	for _, removed := range []string{"B3", "Traceparent", "X-Opencode-Project", "X-Opencode-Session-Id", "X-Session-Id", "X-Session-Affinity"} {
		if h.Get(removed) != "" {
			t.Fatalf("unexpected header %s = %q", removed, h.Get(removed))
		}
	}
	if h.Get("Content-Encoding") != "gzip" {
		t.Fatalf("content encoding = %q", h.Get("Content-Encoding"))
	}
	var sent map[string]any
	if err := json.Unmarshal(decodedRequestBody(t, plan.HTTP), &sent); err != nil {
		t.Fatal(err)
	}
	if sent["stream"] != true || sent["model"] != "big-pickle" {
		t.Fatalf("body = %v", sent)
	}
	options, _ := sent["stream_options"].(map[string]any)
	if options["include_usage"] != true {
		t.Fatalf("stream options = %v", sent["stream_options"])
	}
	tools, _ := sent["tools"].([]any)
	names := toolNames(tools)
	for _, core := range []string{"bash", "edit", "glob", "grep", "read", "shell", "write"} {
		if !names[core] {
			t.Fatalf("core tool %q missing from %v", core, names)
		}
	}
	messages, _ := sent["messages"].([]any)
	if len(messages) != 2 || messages[0].(map[string]any)["role"] != "system" {
		t.Fatalf("messages = %v", messages)
	}
	text := textOf(messages[0].(map[string]any)["content"])
	if !strings.Contains(text, "<env>") || !strings.Contains(text, "  Working directory: ") ||
		strings.Contains(text, "Working directory: unknown") {
		t.Fatalf("environment = %q", text)
	}
}

func TestPrepareRequestKeepsAnExistingEnvironmentBlock(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	body, _ := json.Marshal(map[string]any{
		"model": "big-pickle",
		"messages": []map[string]any{
			{"role": "system", "content": "prompt\n\n<env>\n  Working directory: /work\n  Is directory a git repo: no\n</env>"},
			{"role": "user", "content": "hi"},
		},
	})
	plan, err := prepareRequest(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, sender)
	if err != nil {
		t.Fatal(err)
	}
	text := textOf(plan.Chat["messages"].([]any)[0].(map[string]any)["content"])
	if strings.Count(text, "<env>") != 1 {
		t.Fatalf("the block was added twice: %q", text)
	}
	if session := plan.HTTP.Headers.Get("X-Opencode-Session"); !strings.HasPrefix(session, "ses_") || len(session) != len("ses_")+26 {
		t.Fatalf("session = %q", session)
	}
}

func TestExecuteAggregatesTheStreamAndMapsTools(t *testing.T) {
	resetPluginState()
	var upstream pluginapi.HTTPRequest
	sender := testDiscovery().sender()
	sender.reply = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/inference/openai/v1/chat/completions") {
			upstream = req
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Headers:    http.Header{"Content-Type": {"text/event-stream"}},
				Body: []byte("data: {\"id\":\"chat-1\",\"model\":\"big-pickle\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello \"}}]}\n\n" +
					"data: {\"id\":\"chat-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"tool_0\",\"arguments\":\"{\\\"a\\\"\"}}]}}]}\n\n" +
					"data: {\"id\":\"chat-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\":1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: {\"id\":\"chat-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2,\"total_tokens\":11}}\n\n" +
					"data: [DONE]\n\n"),
			}, nil
		}
		return testDiscovery().sender().reply(req)
	}
	body, _ := json.Marshal(map[string]any{
		"model": "big-pickle",
		"messages": []map[string]any{
			{"role": "system", "content": "You are a test agent."},
			{"role": "user", "content": "hi"},
		},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "ReportFindings", "parameters": map[string]any{"type": "object"}}},
			{"type": "function", "function": map[string]any{"name": "ScheduleWakeup", "parameters": map[string]any{"type": "object"}}},
		},
	})
	resp, err := execute(pluginapi.ExecutorRequest{
		AuthID:      authIDFor(testCredentialObject(t)),
		Model:       "big-pickle",
		Payload:     body,
		StorageJSON: testCredential(),
		Headers:     http.Header{"X-Session-Id": {"sess-1"}},
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "chat.completion" || out.Model != "big-pickle" || len(out.Choices) != 1 {
		t.Fatalf("completion = %s", resp.Payload)
	}
	if out.Choices[0].Message.Content != "Hello " || out.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("choice = %+v", out.Choices[0])
	}
	calls := out.Choices[0].Message.ToolCalls
	if len(calls) != 1 || calls[0].Function.Name != "ReportFindings" || calls[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("tool calls = %+v", calls)
	}
	if out.Usage["total_tokens"] != float64(11) {
		t.Fatalf("usage = %v", out.Usage)
	}
	if upstream.Headers.Get("Authorization") != "Bearer oc_test_access_token" {
		t.Fatalf("upstream headers = %v", upstream.Headers)
	}
	if upstream.Headers.Get("User-Agent") != "opencode/latest/2.6.7/desktop" || upstream.Headers.Get("X-Opencode-Client") != "desktop" {
		t.Fatalf("upstream identity = %v", upstream.Headers)
	}
	if upstream.Headers.Get("Content-Encoding") != "gzip" {
		t.Fatalf("upstream content encoding = %q", upstream.Headers.Get("Content-Encoding"))
	}
	var sent map[string]any
	if err := json.Unmarshal(decodedRequestBody(t, upstream), &sent); err != nil {
		t.Fatal(err)
	}
	names := toolNames(sent["tools"].([]any))
	if !names["tool_0"] || !names["tool_1"] || names["ReportFindings"] || names["ScheduleWakeup"] {
		t.Fatalf("agent tools were not universally aliased: %v", names)
	}
}

func TestAModelTheLiveListLeftOutIsNotServedFromTheBootstrap(t *testing.T) {
	resetPluginState()
	// big-pickle is in the shipped list, but the live list no longer gives it
	// free. Serving it from the bootstrap would earn the same refusal again.
	sender := discoveryReply{listing: `{"data":[{"id":"cat-jam-free"}]}`}.sender()
	body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := execute(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != "unknown_model" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(perr.Message, "cat-jam-free") {
		t.Fatalf("message = %q", perr.Message)
	}
}

func TestExecuteMapsRefusals(t *testing.T) {
	resetPluginState()
	cases := []struct {
		status   int
		body     string
		want     int
		code     string
		contains string
	}{
		{429, `{"error":{"message":"Free models work in OpenCode","type":"FreeUsageLimitError"}}`, 429, "rate_limited", "00:00 UTC"},
		{403, `{"error":{"message":"can only be used from within OpenCode","type":"FreeTierError"}}`, 403, "forbidden", "Update the plugin"},
		{401, `{"error":{"message":"unauthorized"}}`, 401, "reauth_required", "sign in again"},
		{500, `{"error":{"message":"boom"}}`, 502, "upstream_error", "boom"},
		{404, `{"error":{"message":"model not found"}}`, 404, "not_found", "model not found"},
	}
	for _, tc := range cases {
		sender := testDiscovery().sender()
		sender.reply = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/inference/openai/v1/chat/completions") {
				return jsonReply(tc.status, tc.body), nil
			}
			return testDiscovery().sender().reply(req)
		}
		body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
		_, err := execute(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, sender)
		var perr *pluginabi.Error
		if !errors.As(err, &perr) {
			t.Fatalf("%d: err = %#v", tc.status, err)
		}
		if perr.HTTPStatus != tc.want || perr.Code != tc.code || !strings.Contains(perr.Message, tc.contains) {
			t.Fatalf("%d: %d %s %q", tc.status, perr.HTTPStatus, perr.Code, perr.Message)
		}
	}
}

func TestExecuteRejectsUnknownModelsWithTheFreeList(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	body, _ := json.Marshal(map[string]any{"model": "gpt-9", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := execute(pluginapi.ExecutorRequest{Model: "gpt-9", Payload: body, StorageJSON: testCredential()}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusBadRequest || perr.Code != "unknown_model" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(perr.Message, "big-pickle") || !strings.Contains(perr.Message, "brand-new-free") {
		t.Fatalf("message = %q", perr.Message)
	}
}

func TestACanceledRequestIsTheCallersNotTheCredentials(t *testing.T) {
	resetPluginState()
	cases := []struct {
		cause    string
		status   int
		code     string
		contains string
	}{
		{"context canceled", 499, "client_closed", "caller closed the request"},
		{"Post \"https://opencode.ai\": context deadline exceeded", http.StatusGatewayTimeout, "upstream_timeout", "time limit"},
		{"upstream connect error", 503, "transport_error", "transport failed"},
	}
	for _, tc := range cases {
		sender := testDiscovery().sender()
		sender.reply = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/inference/openai/v1/chat/completions") {
				return pluginapi.HTTPResponse{}, &transportError{cause: tc.cause}
			}
			return testDiscovery().sender().reply(req)
		}
		body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
		_, err := execute(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, sender)
		var perr *pluginabi.Error
		if !errors.As(err, &perr) || perr.HTTPStatus != tc.status || perr.Code != tc.code {
			t.Fatalf("%q: %#v", tc.cause, err)
		}
		if !strings.Contains(perr.Message, tc.contains) {
			t.Fatalf("%q: message %q", tc.cause, perr.Message)
		}
	}
}

func TestExecuteStreamForwardsBareFramesAndMapsTools(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	chunks := [][]byte{
		[]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi\"}}]}\n"),
		[]byte("\ndata: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"tool_0\",\"arguments\":\"{\\\"a\\\"\"}}]}}]}\n"),
		[]byte("\ndata: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\":1}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"),
	}
	next := 0
	var emitted [][]byte
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		if next >= len(chunks) {
			return hostReadResponse{Done: true}, nil
		}
		chunk := chunks[next]
		next++
		return hostReadResponse{Payload: chunk, Done: next == len(chunks)}, nil
	}
	emitStreamFrame = func(id string, payload []byte) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		return nil
	}
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{
		"model":    "big-pickle",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "ReportFindings"}},
			{"type": "function", "function": map[string]any{"name": "ScheduleWakeup"}},
		},
	})
	out, err := executeStream(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, "cb", "stream-out", sender)
	if err != nil {
		t.Fatal(err)
	}
	if out["headers"] == nil {
		t.Fatal("no response headers")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream pump never returned")
	}
	joined := string(bytesJoin(emitted))
	if !strings.Contains(joined, "\"content\":\"Hi\"") {
		t.Fatalf("frames = %q", joined)
	}
	if !strings.Contains(joined, "\"name\":\"ReportFindings\"") || !strings.Contains(joined, "\"arguments\":\"{\\\"a\\\":1}\"") {
		t.Fatalf("tool call was not mapped back: %q", joined)
	}
	// The pump forwards bare data payloads: the host's handler owns the SSE
	// framing, and a framed payload would be wrapped again ("data: data: ...").
	if strings.Contains(joined, "data:") || strings.Contains(joined, "[DONE]") {
		t.Fatalf("frames carry SSE framing = %q", joined)
	}
}

func TestExecuteStreamEndsACutShortReply(t *testing.T) {
	resetPluginState()
	previous := firstFrameWindow
	firstFrameWindow = 40 * time.Millisecond
	defer func() { firstFrameWindow = previous }()
	sender := testDiscovery().sender()
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	reads := 0
	readStreamChunk = func(string) (hostReadResponse, error) {
		reads++
		if reads == 1 {
			return hostReadResponse{Payload: []byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")}, nil
		}
		return hostReadResponse{Done: true}, nil
	}
	var emitted [][]byte
	emitStreamFrame = func(id string, payload []byte) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		return nil
	}
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	if _, err := executeStream(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, "cb", "stream-out", sender); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream pump never returned")
	}
	joined := string(bytesJoin(emitted))
	if !strings.Contains(joined, "cut short") || !strings.Contains(joined, "\"finish_reason\":\"stop\"") {
		t.Fatalf("cut-short ending = %q", joined)
	}
}

func TestExecuteStreamEndsWithToolCallsWhenUpstreamClosesBeforeDone(t *testing.T) {
	resetPluginState()
	previous := firstFrameWindow
	firstFrameWindow = 40 * time.Millisecond
	defer func() { firstFrameWindow = previous }()
	sender := testDiscovery().sender()
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	reads := 0
	readStreamChunk = func(string) (hostReadResponse, error) {
		reads++
		if reads == 1 {
			return hostReadResponse{Payload: []byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"tool_0\",\"arguments\":\"{\\\"a\\\":1}\"}}]}}]}\n\n")}, nil
		}
		return hostReadResponse{}, &transportError{cause: "unexpected EOF"}
	}
	var emitted [][]byte
	emitStreamFrame = func(id string, payload []byte) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		return nil
	}
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{
		"model":    "big-pickle",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "ReportFindings"}},
			{"type": "function", "function": map[string]any{"name": "ScheduleWakeup"}},
		},
	})
	if _, err := executeStream(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, "cb", "stream-out", sender); err != nil {
		t.Fatalf("an upstream close after a tool call became an error: %v", err)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream pump never returned")
	}
	joined := string(bytesJoin(emitted))
	if !strings.Contains(joined, `"name":"ReportFindings"`) || !strings.Contains(joined, `"finish_reason":"tool_calls"`) {
		t.Fatalf("tool call tail = %q", joined)
	}
}

func TestExecuteStreamRejectsARefusalInsideAnOKStream(t *testing.T) {
	resetPluginState()
	sender := testDiscovery().sender()
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		return hostReadResponse{Payload: []byte("data: {\"error\":{\"message\":\"Free models work in OpenCode\",\"type\":\"FreeUsageLimitError\"}}\n\n"), Done: true}, nil
	}
	emitStreamFrame = func(id string, payload []byte) error { return nil }
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
	}()
	body, _ := json.Marshal(map[string]any{"model": "big-pickle", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := executeStream(pluginapi.ExecutorRequest{Model: "big-pickle", Payload: body, StorageJSON: testCredential()}, "cb", "stream-out", sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("err = %#v", err)
	}
}

func TestCountTokensIsNotInvented(t *testing.T) {
	_, err := countTokens()
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusNotImplemented {
		t.Fatalf("err = %#v", err)
	}
}

func TestQuotaDescribesThePlanWithoutBuckets(t *testing.T) {
	resetPluginState()
	describe := quotaDescription()
	if describe.SupportedProviders[0] != credentialProvider || describe.SupportsReset {
		t.Fatalf("describe = %+v", describe)
	}
	quota, err := quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: testCredential()})
	if err != nil {
		t.Fatal(err)
	}
	if quota.Subscription == nil || quota.Subscription.Plan != authLabel || len(quota.Groups) != 0 {
		t.Fatalf("quota = %+v", quota)
	}
	if _, err := quotaReset(); err == nil {
		t.Fatal("a reset was offered")
	}
}

func TestVersionIsRaisedByOpenCodesUpdater(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasPrefix(req.URL, versionURL) {
			if !strings.Contains(req.URL, "current=2.6.7") {
				t.Fatalf("version URL = %s", req.URL)
			}
			return jsonReply(200, `{"version":"2.7.1"}`), nil
		}
		return jsonReply(404, `{}`), nil
	}}
	if got := currentVersion(sender); got != "2.7.1" {
		t.Fatalf("version = %q", got)
	}
	if sender.count() != 1 {
		t.Fatalf("version asked %d times", sender.count())
	}
	// A stale mirror that answers an older version is never taken.
	zen.mu.Lock()
	zen.versionAt = time.Time{}
	zen.mu.Unlock()
	stale := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"version":"2.0.0"}`), nil
	}}
	if got := currentVersion(stale); got != "2.7.1" {
		t.Fatalf("version after a stale answer = %q", got)
	}
}

func TestConfigurationValidation(t *testing.T) {
	resetPluginState()
	valid := []string{
		"",
		"max_concurrency: 5",
		"opencode_version: 2.3.0",
		"exclude_models: [big-pickle]",
	}
	for _, raw := range valid {
		if err := configure([]byte(raw)); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
	}
	invalid := []string{
		"max_concurrency: 0",
		"max_concurrency: 101",
		"opencode_version: \"\"",
		"opencode_version: 2.2.5 ; rm -rf /",
	}
	for _, raw := range invalid {
		if err := configure([]byte(raw)); err == nil {
			t.Fatalf("%q was accepted", raw)
		}
	}
	if err := configure(nil); err != nil {
		t.Fatal(err)
	}
}

func toolNames(tools []any) map[string]bool {
	out := map[string]bool{}
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if fn, ok := tool["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				out[name] = true
			}
		}
	}
	return out
}

func bytesJoin(parts [][]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
