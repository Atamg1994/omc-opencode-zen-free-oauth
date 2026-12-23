package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func makeTestCredentialDB(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE credential (id TEXT, integration_id TEXT, label TEXT, value TEXT, active INTEGER, time_updated INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO credential (id, integration_id, label, value, active, time_updated) VALUES ('cred_1','opencode','user@example.com',?,1,1)`, value); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEnvCredentialWorksWithoutLocalFiles(t *testing.T) {
	resetPluginState()
	t.Setenv("OPENCODE_ACCESS_TOKEN", "st_env_access")
	t.Setenv("OPENCODE_REFRESH_TOKEN", "rt_env_refresh")
	t.Setenv("OPENCODE_TOKEN_EXPIRES", "4102444800000")
	c, err := readCredential([]byte(`{"access":"public"}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Access != "st_env_access" || c.Refresh != "rt_env_refresh" || c.Expires != 4102444800000 {
		t.Fatalf("credential = %+v", c)
	}
}

func TestReadCredentialFromOpenCodeSQLite(t *testing.T) {
	resetPluginState()
	path := makeTestCredentialDB(t, `{"type":"oauth","methodID":"device","access":"st_sqlite_access","refresh":"rt_sqlite_refresh","expires":4102444800000,"metadata":{"email":"user@example.com"}}`)
	if err := configure([]byte("auth_file: " + strconv.Quote(path) + "\n")); err != nil {
		t.Fatal(err)
	}
	c, err := readCredential([]byte(`{"access":"public"}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Access != "st_sqlite_access" || c.Refresh != "rt_sqlite_refresh" {
		t.Fatalf("credential = %+v", c)
	}
}

func TestDBRefreshUpdatesOpenCodeCredential(t *testing.T) {
	resetPluginState()
	path := makeTestCredentialDB(t, `{"type":"oauth","methodID":"device","access":"st_old","refresh":"rt_old","expires":1000,"metadata":{"email":"user@example.com"}}`)
	if err := configure([]byte("auth_file: " + strconv.Quote(path) + "\n")); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case req.URL == refreshEndpoint:
			return jsonReply(200, `{"access_token":"st_new","refresh_token":"rt_new","expires_in":3600}`), nil
		case strings.HasPrefix(req.URL, versionURL):
			return jsonReply(404, `{}`), nil
		default:
			return jsonReply(404, `{}`), nil
		}
	}}
	c, err := resolveCredential([]byte(`{"access":"public"}`), sender)
	if err != nil {
		t.Fatal(err)
	}
	if c.Access != "st_new" || c.Refresh != "rt_new" {
		t.Fatalf("credential = %+v", c)
	}
	updated, ok := readCredentialDB(path)
	if !ok || updated.Access != "st_new" || updated.Refresh != "rt_new" {
		t.Fatalf("database was not updated: %+v %v", updated, ok)
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM credential WHERE integration_id='opencode'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if json.Unmarshal([]byte(value), &stored) != nil || stored["metadata"] == nil {
		t.Fatalf("metadata was not preserved: %s", value)
	}
}

func TestParseOpenCodeAuthFile(t *testing.T) {
	raw := []byte(`{"opencode":{"type":"oauth","access":"oc_access","refresh":"oc_refresh","expires":4102444800000},"anthropic":{"type":"api","key":"sk-x"}}`)
	c, ok := parseCredentialFile(raw)
	if !ok {
		t.Fatal("the OpenCode auth.json was not parsed")
	}
	if c.Access != "oc_access" || c.Refresh != "oc_refresh" || c.Expires != 4102444800000 || c.Type != "oauth" {
		t.Fatalf("credential = %+v", c)
	}
}

func TestLegacyPublicCredentialMigratesToLocalOAuth(t *testing.T) {
	resetPluginState()
	writeTestAuthFile(t, `{"opencode":{"type":"oauth","access":"oc_local_access","refresh":"oc_local_refresh","expires":4102444800000}}`)
	c, err := readCredential([]byte(`{"access":"public"}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Access != "oc_local_access" || c.Refresh != "oc_local_refresh" {
		t.Fatalf("credential = %+v", c)
	}
}

func TestCredentialExpiryUsesMillisecondsAndSixtySecondSkew(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := credential{Access: "oc_access", Expires: now.Add(30 * time.Second).UnixMilli()}
	if !c.expiring(now) {
		t.Fatal("a token expiring in 30s was not treated as expiring")
	}
	c.Expires = now.Add(2 * time.Minute).UnixMilli()
	if c.expiring(now) {
		t.Fatal("a token expiring in 2m was treated as expiring")
	}
	// A seconds-based legacy value is scaled to milliseconds.
	c.Expires = now.Add(2 * time.Minute).Unix()
	if c.expiring(now) {
		t.Fatal("a seconds-based expiry was not scaled")
	}
}

func TestExpiredTokenIsRefreshedAndWrittenBack(t *testing.T) {
	resetPluginState()
	path := writeTestAuthFile(t, `{"opencode":{"type":"oauth","access":"oc_old_access","refresh":"oc_refresh_1","expires":1000}}`)
	var refreshCalls int
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case req.URL == refreshEndpoint:
			refreshCalls++
			if req.Method != http.MethodPost || req.Headers.Get("Content-Type") != "application/x-www-form-urlencoded" {
				t.Fatalf("refresh request = %+v", req)
			}
			if !strings.Contains(string(req.Body), "grant_type=refresh_token") ||
				!strings.Contains(string(req.Body), "refresh_token=oc_refresh_1") ||
				!strings.Contains(string(req.Body), "client_id=opencode-desktop") {
				t.Fatalf("refresh body = %s", req.Body)
			}
			return jsonReply(200, `{"access_token":"oc_new_access","refresh_token":"oc_refresh_2","expires_in":3600}`), nil
		case strings.HasPrefix(req.URL, versionURL):
			return jsonReply(404, `{}`), nil
		default:
			return jsonReply(404, `{}`), nil
		}
	}}
	c, err := resolveCredential([]byte(`{"access":"public"}`), sender)
	if err != nil {
		t.Fatal(err)
	}
	if c.Access != "oc_new_access" || c.Refresh != "oc_refresh_2" || refreshCalls != 1 {
		t.Fatalf("credential = %+v, refresh calls = %d", c, refreshCalls)
	}
	if c.expiring(time.Now()) {
		t.Fatal("the refreshed token is already expiring")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	entry := document["opencode"]
	if entry["access"] != "oc_new_access" || entry["refresh"] != "oc_refresh_2" || entry["type"] != "oauth" {
		t.Fatalf("auth.json was not updated atomically: %v", entry)
	}
	if _, ok := entry["expires"]; !ok {
		t.Fatalf("expires was not written: %v", entry)
	}
}

func TestExplicitAuthFileIsAuthoritative(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	path := filepath.Join(dir, "custom-auth.json")
	if err := os.WriteFile(path, []byte(`{"opencode":{"type":"oauth","access":"oc_custom","expires":4102444800000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := configure([]byte("auth_file: " + path + "\n")); err != nil {
		t.Fatal(err)
	}
	candidates := authFileCandidates()
	if len(candidates) != 1 || candidates[0] != path {
		t.Fatalf("candidates = %v", candidates)
	}
	c, err := readCredential([]byte(`{"access":"public"}`))
	if err != nil || c.Access != "oc_custom" {
		t.Fatalf("credential = %+v, %v", c, err)
	}
}
