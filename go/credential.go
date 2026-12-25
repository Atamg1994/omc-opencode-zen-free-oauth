package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	_ "modernc.org/sqlite"
)

// credentialProvider is the provider key every credential this plugin writes
// carries, and the identifier CPA routes executions and quota by.
const credentialProvider = "opencode-zen-free-oauth"

// legacyCredentialProvider is the provider key older releases of this plugin
// wrote into auth files. It is still claimed so those personal tokens migrate
// instead of requiring a fresh sign-in.
const legacyCredentialProvider = "opencode-zen-free"

// legacyPublicKey is the shared key older releases sent. A credential carrying
// it is migrated to the personal OAuth token from the local OpenCode auth file.
const legacyPublicKey = "public"

// authFileNamePrefix names the persisted auth file. The rest of the name is
// derived from the access token, so several personal accounts can coexist.
const authFileNamePrefix = "opencode-zen-oauth-"

// credential is the persisted auth storage: the personal OpenCode OAuth token
// (or an API key) and the refresh material OpenCode wrote next to it.
type credential struct {
	Type    string `json:"type,omitempty"`
	Access  string `json:"access"`
	Refresh string `json:"refresh,omitempty"`
	Email   string `json:"email,omitempty"`
	// Expires is the access token expiry in Unix milliseconds, the unit
	// OpenCode's auth.json uses. Zero means the issuer gave no lifetime.
	Expires int64 `json:"expires,omitempty"`
}

// valid reports a credential that can be sent to OpenCode.
func (c credential) valid() bool {
	access := strings.TrimSpace(c.Access)
	return access != "" && access != legacyPublicKey
}

// normalizedExpires is the expiry in Unix milliseconds. Older files stored
// seconds; a value that small is scaled so both spellings work.
func (c credential) normalizedExpires() int64 {
	if c.Expires <= 0 {
		return 0
	}
	if c.Expires < 1_000_000_000_000 {
		return c.Expires * 1000
	}
	return c.Expires
}

// expiring reports a token due for renewal with a 60 second safety margin, so
// a request never starts with a token that expires in flight.
func (c credential) expiring(now time.Time) bool {
	expires := c.normalizedExpires()
	if expires == 0 {
		return false
	}
	return now.UnixMilli() >= expires-60_000
}

// accessToken is the bearer value sent to OpenCode.
func (c credential) accessToken() string { return strings.TrimSpace(c.Access) }

// readCredential reads a stored credential. A legacy public or empty key is
// resolved from the local OpenCode auth file; a personal token is accepted as
// is.
func readCredential(b []byte) (credential, error) {
	if c, ok := parseCredentialObject(b); ok && c.valid() {
		return c, nil
	}
	if c, _, ok := loadLocalCredential(); ok && c.valid() {
		return c, nil
	}
	if c, _, ok := scanAuthDir(); ok && c.valid() {
		return c, nil
	}
	return credential{}, errors.New("invalid OpenCode Zen credential")
}

// parseCredentialObject reads either one credential object or an OpenCode
// auth.json map keyed by provider id.
func parseCredentialObject(raw []byte) (credential, bool) {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return credential{}, false
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return credential{}, false
	}
	if c, ok := credentialFromMap(object); ok {
		return c, true
	}
	for _, key := range []string{"opencode", credentialProvider, legacyCredentialProvider, "opencode-go"} {
		if entry, ok := object[key].(map[string]any); ok {
			if c, ok := credentialFromMap(entry); ok {
				return c, true
			}
		}
	}
	for _, value := range object {
		entry, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if c, ok := credentialFromMap(entry); ok {
			return c, true
		}
	}
	return credential{}, false
}

// credentialFromMap reads one object's token fields, accepting both the
// OpenCode names and the snake_case OAuth names other files use.
func credentialFromMap(object map[string]any) (credential, bool) {
	c := credential{
		Type:    stringField(object, "type"),
		Access:  firstField(object, "access", "access_token", "key", "token"),
		Refresh: firstField(object, "refresh", "refresh_token"),
		Email:   stringField(object, "email"),
	}
	if c.Email == "" {
		if metadata, ok := object["metadata"].(map[string]any); ok {
			c.Email = stringField(metadata, "email")
		}
	}
	if c.Access == "" {
		return credential{}, false
	}
	if c.Type == "" {
		if _, ok := object["key"]; ok {
			c.Type = "api"
		} else {
			c.Type = "oauth"
		}
	}
	c.Expires = expiresField(object)
	return c, true
}

func stringField(object map[string]any, key string) string {
	value, _ := object[key].(string)
	return strings.TrimSpace(value)
}

func firstField(object map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := stringField(object, key); value != "" {
			return value
		}
	}
	return ""
}

func expiresField(object map[string]any) int64 {
	for _, key := range []string{"expires", "expires_at", "expiry"} {
		value, ok := object[key]
		if !ok {
			continue
		}
		switch v := value.(type) {
		case float64:
			return int64(v)
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return n
			}
		case string:
			text := strings.TrimSpace(v)
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				return n
			}
			if at, err := time.Parse(time.RFC3339, text); err == nil {
				return at.UnixMilli()
			}
		}
	}
	return 0
}

// authFileCandidates lists where an OpenCode auth.json may live: the
// configured path, the environment, the standard per-user locations, and the
// CPA auth directory.
func authFileCandidates() []string {
	var out []string
	if configured := strings.TrimSpace(getConfig().AuthFile); configured != "" {
		// An explicit path is authoritative: a stale token in a standard
		// location must never shadow the file the operator named.
		return []string{configured}
	}
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		for _, existing := range out {
			if existing == path {
				return
			}
		}
		out = append(out, path)
	}
	add(os.Getenv("OPENCODE_AUTH_FILE"))
	add(os.Getenv("OPENCODE_ZEN_AUTH_FILE"))
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		add(filepath.Join(xdg, "opencode", "auth.json"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		add(filepath.Join(home, ".local", "share", "opencode", "auth.json"))
		add(filepath.Join(home, ".config", "opencode", "auth.json"))
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		add(filepath.Join(local, "opencode", "auth.json"))
	}
	if roaming := strings.TrimSpace(os.Getenv("APPDATA")); roaming != "" {
		add(filepath.Join(roaming, "opencode", "auth.json"))
	}
	if dir := strings.TrimSpace(knownAuthDir()); dir != "" {
		add(filepath.Join(dir, "auth.json"))
		add(filepath.Join(dir, "opencode.json"))
	}
	return out
}

// envCredential reads a token supplied by the environment, for a host that has
// no OpenCode install of its own. The files remain the preferred source when
// the variable is unset.
func envCredential() (credential, bool) {
	access := strings.TrimSpace(firstNonEmpty(os.Getenv("OPENCODE_ACCESS_TOKEN"), os.Getenv("OPENCODE_ZEN_ACCESS_TOKEN")))
	if access == "" {
		return credential{}, false
	}
	c := credential{
		Type:    "oauth",
		Access:  access,
		Refresh: strings.TrimSpace(firstNonEmpty(os.Getenv("OPENCODE_REFRESH_TOKEN"), os.Getenv("OPENCODE_ZEN_REFRESH_TOKEN"))),
	}
	if raw := strings.TrimSpace(firstNonEmpty(os.Getenv("OPENCODE_TOKEN_EXPIRES"), os.Getenv("OPENCODE_ZEN_TOKEN_EXPIRES"))); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			c.Expires = n
		}
	}
	if !c.valid() {
		return credential{}, false
	}
	return c, true
}

// loadLocalCredential reads the first usable credential from the candidate
// files. A non-expired token wins; an expired one with a refresh token is
// returned so the caller can renew it.
func loadLocalCredential() (credential, string, bool) {
	if c, ok := envCredential(); ok {
		return c, "", true
	}
	var expired credential
	expiredPath := ""
	for _, path := range authFileCandidates() {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		c, ok := parseCredentialFile(raw)
		if !ok || !c.valid() {
			continue
		}
		if !c.expiring(time.Now()) {
			return c, path, true
		}
		if expired.Refresh == "" && c.Refresh != "" {
			expired, expiredPath = c, path
		}
	}
	// OpenCode 2.6.x keeps the OAuth credential in SQLite rather than
	// auth.json, so the database is the next source.
	if c, dbPath, ok := loadCredentialFromDB(); ok {
		if !c.expiring(time.Now()) {
			return c, dbPath, true
		}
		if expired.Refresh == "" && c.Refresh != "" {
			expired, expiredPath = c, dbPath
		}
	}
	if expired.Refresh != "" {
		return expired, expiredPath, true
	}
	return credential{}, "", false
}

// parseCredentialFile prefers the "opencode" entry of an auth.json map and
// falls back to the first usable credential object.
func parseCredentialFile(raw []byte) (credential, bool) {
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return credential{}, false
	}
	for _, key := range []string{"opencode", credentialProvider, legacyCredentialProvider} {
		if entry, ok := object[key].(map[string]any); ok {
			if c, ok := credentialFromMap(entry); ok {
				return c, true
			}
		}
	}
	if c, ok := credentialFromMap(object); ok {
		return c, true
	}
	for _, value := range object {
		entry, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if c, ok := credentialFromMap(entry); ok {
			return c, true
		}
	}
	return credential{}, false
}

// scanAuthDir looks for an OpenCode credential among CPA's persisted auth
// files, which are named by provider. An email-named file wins over an older
// hash-named one so the newest naming is preferred.
func scanAuthDir() (credential, string, bool) {
	dir := strings.TrimSpace(knownAuthDir())
	if dir == "" {
		return credential{}, "", false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return credential{}, "", false
	}
	var fallback credential
	fallbackPath := ""
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		name := strings.ToLower(entry.Name())
		if !strings.Contains(name, "opencode") && name != "auth.json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		c, ok := parseCredentialFile(raw)
		if !ok || !c.valid() {
			continue
		}
		if entry.Name() == authIDFor(c) {
			return c, path, true
		}
		if fallback.Access == "" {
			fallback, fallbackPath = c, path
		}
	}
	if fallback.Access != "" {
		return fallback, fallbackPath, true
	}
	return credential{}, "", false
}

// opencodeIntegrationID is the provider key OpenCode 2.6.x writes in its
// SQLite credential table.
const opencodeIntegrationID = "opencode"

// isDatabasePath reports whether a configured path names an OpenCode SQLite
// database rather than an auth.json file.
func isDatabasePath(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	return strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3")
}

// authDBPaths lists where OpenCode's SQLite credential store may live. An
// explicit auth_file wins: a .db path uses that database, an auth.json path
// keeps the database out of the search so a test or an operator's choice is
// never shadowed.
func authDBPaths() []string {
	if configured := strings.TrimSpace(getConfig().AuthFile); configured != "" {
		if isDatabasePath(configured) {
			return []string{configured}
		}
		return nil
	}
	var out []string
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		for _, existing := range out {
			if existing == path {
				return
			}
		}
		out = append(out, path)
	}
	add(os.Getenv("OPENCODE_DB"))
	add(os.Getenv("OPENCODE_AUTH_DB"))
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		add(filepath.Join(xdg, "opencode", "opencode.db"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		add(filepath.Join(home, ".local", "share", "opencode", "opencode.db"))
		add(filepath.Join(home, ".config", "opencode", "opencode.db"))
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		add(filepath.Join(local, "opencode", "opencode.db"))
	}
	if roaming := strings.TrimSpace(os.Getenv("APPDATA")); roaming != "" {
		add(filepath.Join(roaming, "opencode", "opencode.db"))
	}
	if dir := strings.TrimSpace(knownAuthDir()); dir != "" {
		add(filepath.Join(dir, "opencode.db"))
	}
	return out
}

func sqliteDSN(path string) string {
	return "file:" + filepath.ToSlash(path) + "?mode=rw&_pragma=busy_timeout(3000)"
}

// loadCredentialFromDB reads the active OpenCode OAuth credential from its
// SQLite store, which OpenCode 2.6.x uses instead of auth.json.
func loadCredentialFromDB() (credential, string, bool) {
	for _, path := range authDBPaths() {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		if c, ok := readCredentialDB(path); ok && c.valid() {
			return c, path, true
		}
	}
	return credential{}, "", false
}

// readCredentialDB reads the credential table, then the older account tables.
func readCredentialDB(path string) (credential, bool) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return credential{}, false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.Query(`SELECT value FROM credential WHERE integration_id = ? ORDER BY active DESC, time_updated DESC`, opencodeIntegrationID)
	if err == nil {
		for rows.Next() {
			var value string
			if rows.Scan(&value) != nil {
				continue
			}
			if c, ok := parseCredentialObject([]byte(value)); ok && c.valid() {
				rows.Close()
				return c, true
			}
		}
		rows.Close()
	}
	for _, query := range []string{
		`SELECT access_token, refresh_token, token_expiry FROM control_account WHERE active = 1 LIMIT 1`,
		`SELECT access_token, refresh_token, token_expiry FROM account ORDER BY time_updated DESC LIMIT 1`,
	} {
		var access, refresh string
		var expires int64
		if err := db.QueryRow(query).Scan(&access, &refresh, &expires); err != nil {
			continue
		}
		c := credential{Type: "oauth", Access: strings.TrimSpace(access), Refresh: strings.TrimSpace(refresh), Expires: expires}
		if c.valid() {
			return c, true
		}
	}
	return credential{}, false
}

// writeCredentialDB updates the active credential row in place, preserving
// OpenCode's metadata, so the desktop client shares the refreshed token.
func writeCredentialDB(path string, c credential) error {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	var value string
	if err := tx.QueryRow(`SELECT value FROM credential WHERE integration_id = ? ORDER BY active DESC, time_updated DESC LIMIT 1`, opencodeIntegrationID).Scan(&value); err != nil {
		_ = tx.Rollback()
		return err
	}
	var object map[string]any
	if json.Unmarshal([]byte(value), &object) != nil || object == nil {
		object = map[string]any{}
	}
	object["type"] = "oauth"
	object["access"] = c.Access
	if c.Refresh != "" {
		object["refresh"] = c.Refresh
	}
	if c.Expires > 0 {
		object["expires"] = c.Expires
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.Exec(`UPDATE credential SET value = ?, time_updated = ? WHERE integration_id = ?`, string(encoded), now, opencodeIntegrationID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Older tables may mirror the same account; keep them in step on a best
	// effort basis.
	_, _ = db.Exec(`UPDATE control_account SET access_token = ?, refresh_token = ?, token_expiry = ? WHERE active = 1`, c.Access, c.Refresh, c.Expires)
	return nil
}

// resolveCredential returns a usable credential for a request: the stored one
// when valid, the local OpenCode one when the stored key is legacy or empty,
// and a refreshed token when the access token has expired.
func resolveCredential(storageJSON []byte, sender httpSender) (credential, error) {
	c, ok := parseCredentialObject(storageJSON)
	if !ok || !c.valid() {
		local, path, found := loadLocalCredential()
		if !found {
			local, path, found = scanAuthDir()
		}
		if !found {
			return credential{}, errors.New("invalid OpenCode Zen credential")
		}
		c = local
		if sender != nil && c.expiring(time.Now()) && c.Refresh != "" {
			if refreshed, err := refreshCredentialToken(sender, c); err == nil {
				return persistRefreshedCredential(refreshed, path), nil
			}
		}
		return c, nil
	}
	if c.expiring(time.Now()) {
		if sender != nil && c.Refresh != "" {
			if refreshed, err := refreshCredentialToken(sender, c); err == nil {
				return persistRefreshedCredential(refreshed, ""), nil
			}
		}
		if local, path, found := loadLocalCredential(); found && local.valid() {
			if !local.expiring(time.Now()) {
				return local, nil
			}
			if sender != nil && local.Refresh != "" {
				if refreshed, err := refreshCredentialToken(sender, local); err == nil {
					return persistRefreshedCredential(refreshed, path), nil
				}
			}
			return local, nil
		}
	}
	return c, nil
}

// OpenCode Console is the OAuth issuer for personal OpenCode accounts. The
// plugin runs the same device flow as OpenCode itself, so a host without an
// OpenCode install can still sign in.
const (
	consoleBaseURL      = "https://opencode.ai/console"
	deviceCodeEndpoint  = consoleBaseURL + "/auth/device/code"
	deviceTokenEndpoint = consoleBaseURL + "/auth/device/token"
	refreshEndpoint     = deviceTokenEndpoint
	// refreshClientID is the client id OpenCode Desktop 2.6.7 uses for its
	// device flow and token refresh.
	refreshClientID = "opencode-desktop"
	legacyClientID  = "opencode-cli"
)

var (
	refreshMu     sync.Mutex
	refreshedMemo = map[string]credential{}
)

// refreshCredentialToken renews an OAuth access token with its refresh token.
// A process-wide lock keeps two parallel requests from spending the same
// rotating refresh token.
func refreshCredentialToken(sender httpSender, c credential) (credential, error) {
	if sender == nil || strings.TrimSpace(c.Refresh) == "" {
		return credential{}, errors.New("no refresh token")
	}
	refreshMu.Lock()
	defer refreshMu.Unlock()
	if cached, ok := refreshedMemo[c.Refresh]; ok && !cached.expiring(time.Now()) {
		return cached, nil
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", c.Refresh)
	headers := http.Header{
		"Accept":       {"application/json"},
		"Content-Type": {"application/x-www-form-urlencoded"},
		"User-Agent":   {userAgent(currentVersion(sender))},
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		ExpiresAt    int64  `json:"expires_at"`
	}
	var lastErr error
	refreshed := false
	for _, clientID := range []string{refreshClientID, legacyClientID} {
		form.Set("client_id", clientID)
		resp, err := sender.Do(pluginapi.HTTPRequest{
			Method:  http.MethodPost,
			URL:     refreshEndpoint,
			Headers: headers,
			Body:    []byte(form.Encode()),
		})
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("token refresh refused with HTTP %d", resp.StatusCode)
			continue
		}
		token = struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			ExpiresIn    int64  `json:"expires_in"`
			ExpiresAt    int64  `json:"expires_at"`
		}{}
		if json.Unmarshal(resp.Body, &token) == nil && strings.TrimSpace(token.AccessToken) != "" {
			refreshed = true
			break
		}
		lastErr = errors.New("invalid token refresh answer")
	}
	if !refreshed {
		if lastErr == nil {
			lastErr = errors.New("token refresh failed")
		}
		return credential{}, lastErr
	}
	next := c
	next.Type = "oauth"
	next.Access = strings.TrimSpace(token.AccessToken)
	if strings.TrimSpace(token.RefreshToken) != "" {
		next.Refresh = strings.TrimSpace(token.RefreshToken)
	}
	switch {
	case token.ExpiresIn > 0:
		next.Expires = time.Now().UnixMilli() + token.ExpiresIn*1000
	case token.ExpiresAt > 0:
		next.Expires = token.ExpiresAt
	default:
		next.Expires = 0
	}
	refreshedMemo[next.Refresh] = next
	return next, nil
}

// persistRefreshedCredential writes a renewed token back into the auth.json or
// SQLite database it came from, so the desktop OpenCode client keeps working
// too.
func persistRefreshedCredential(c credential, path string) credential {
	if strings.TrimSpace(path) == "" {
		path = findSourcePathFor(c)
	}
	if path != "" {
		if isDatabasePath(path) {
			_ = writeCredentialDB(path, c)
		} else {
			_ = writeAuthFile(path, c)
		}
	}
	return c
}

// findSourcePathFor locates whichever local store holds this credential.
func findSourcePathFor(c credential) string {
	if path := findAuthFileFor(c); path != "" {
		return path
	}
	for _, path := range authDBPaths() {
		existing, ok := readCredentialDB(path)
		if !ok {
			continue
		}
		if existing.Refresh == c.Refresh || existing.Access == c.Access || existing.Refresh == "" {
			return path
		}
	}
	return ""
}

// findAuthFileFor locates the auth file whose "opencode" entry this credential
// belongs to.
func findAuthFileFor(c credential) string {
	for _, path := range authFileCandidates() {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		existing, ok := parseCredentialFile(raw)
		if !ok {
			continue
		}
		if existing.Refresh == c.Refresh || existing.Access == c.Access || existing.Refresh == "" {
			return path
		}
	}
	return ""
}

// writeAuthFile updates the "opencode" entry of an auth.json atomically,
// preserving every other provider in the file.
func writeAuthFile(path string, c credential) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var document map[string]any
	if json.Unmarshal(raw, &document) != nil || document == nil {
		return errors.New("auth file is not a JSON object")
	}
	entry, ok := document["opencode"].(map[string]any)
	if !ok {
		entry = map[string]any{}
	}
	entry["type"] = "oauth"
	entry["access"] = c.Access
	if c.Refresh != "" {
		entry["refresh"] = c.Refresh
	}
	if c.Expires > 0 {
		entry["expires"] = c.Expires
	}
	document["opencode"] = entry
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".auth.json.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err = tmp.Write(encoded); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(name)
		return err
	}
	_ = os.Chmod(name, 0o600)
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// authIDFor derives the persisted auth id and file name. The account email is
// the identifier a person recognizes and matches the neighbouring plugins'
// "<provider>-<email>.json" files; a token hash is kept only when the email is
// unknown.
func authIDFor(c credential) string {
	if key := emailFileKey(c.Email); key != "" {
		return authFileNamePrefix + key + ".json"
	}
	sum := sha256.Sum256([]byte(c.accessToken()))
	return authFileNamePrefix + hex.EncodeToString(sum[:6]) + ".json"
}

// emailFileKey turns an account email into a safe file name segment. A value
// without a domain is the generic label older files stored, not an identity,
// so it falls back to the token hash.
func emailFileKey(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") {
		return ""
	}
	var b strings.Builder
	for _, r := range email {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '@', r == '.', r == '_', r == '-', r == '+':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	key := strings.Trim(b.String(), ".-")
	if key == "" || !strings.Contains(key, "@") || strings.Contains(key, "..") || len(key) > 120 {
		return ""
	}
	return key
}

// authFor maps a credential to the auth record CPA persists. The id is the
// account email, so signing in with another account adds another auth instead
// of replacing the first, and a person can tell the files apart.
func authFor(c credential) pluginapi.AuthData {
	raw, _ := json.Marshal(c)
	name := authIDFor(c)
	label := firstNonEmpty(c.Email, authLabel)
	next := noRefreshAfter()
	if expires := c.normalizedExpires(); expires > 0 {
		next = time.UnixMilli(expires - 5*60_000).UTC()
	}
	return pluginapi.AuthData{
		Provider:    credentialProvider,
		ID:          name,
		FileName:    name,
		Label:       label,
		StorageJSON: raw,
		Metadata: map[string]any{
			"email":          label,
			"type":           credentialProvider,
			"oauth_provider": credentialProvider,
		},
		NextRefreshAfter: next,
	}
}

// authLabel is what the credential card shows.
const authLabel = "OpenCode Zen"

// noRefreshAfter keeps the host from scheduling a renewal this credential never
// needs. It is re-stated by every refresh answer.
func noRefreshAfter() time.Time { return time.Now().Add(10 * 365 * 24 * time.Hour) }
