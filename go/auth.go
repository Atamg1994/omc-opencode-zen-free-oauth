package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// signInTimeout is how long a sign-in request may be polled when the device
// flow states no lifetime of its own. OpenCode answers expires_in (600 s); that
// is the real window and this is only the fallback.
const signInTimeout = 5 * time.Minute

// signInGrace keeps a completed flow reachable for a couple of minutes after
// the device code expires, so a late panel poll still receives the account.
const signInGrace = 2 * time.Minute

// loginStatePrefix marks a state this plugin minted. The rest of the state is
// the expiry and a nonce; the pending device flow is kept in deviceFlows under
// the whole state.
const loginStatePrefix = credentialProvider + "."

// signInPageURL is the fallback sign-in page when no host transport is
// available to start the OpenCode device flow.
const signInPageURL = "https://opencode.ai/auth"

// deviceFlow is one OpenCode device authorization shared by the panel poll and
// the background watcher that finishes the sign-in on its own.
type deviceFlow struct {
	deviceCode      string
	userCode        string
	verificationURL string
	interval        time.Duration
	deadline        time.Time

	mu      sync.Mutex
	polling bool
	result  *credential
	lastErr string
}

// beginPoll reserves the next token poll so the panel and the background
// watcher never redeem one device code twice at the same time.
func (f *deviceFlow) beginPoll() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.polling || f.result != nil {
		return false
	}
	f.polling = true
	return true
}

func (f *deviceFlow) endPoll(c *credential, errText string) {
	f.mu.Lock()
	f.polling = false
	if c != nil && c.valid() {
		answer := *c
		f.result = &answer
		f.lastErr = ""
	} else {
		f.lastErr = errText
	}
	f.mu.Unlock()
}

func (f *deviceFlow) completed() (credential, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.result == nil {
		return credential{}, false
	}
	return *f.result, true
}

var (
	deviceFlowsMu sync.Mutex
	deviceFlows   = map[string]*deviceFlow{}
)

// startLogin starts a personal OpenCode sign-in. With a host transport the
// plugin runs OpenCode's own OAuth device flow, so the host needs no OpenCode
// install; the poll then receives the personal token and CPA stores it.
func startLogin(req pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	return startLoginWithSender(req, nil)
}

func startLoginWithSender(req pluginapi.AuthLoginStartRequest, sender httpSender) (pluginapi.AuthLoginStartResponse, error) {
	var out pluginapi.AuthLoginStartResponse
	if err := loginEntry(req.Provider); err != nil {
		return out, err
	}
	nonce, err := newNonce()
	if err != nil {
		return out, errors.New("cannot generate login state")
	}
	now := time.Now()
	expires := now.Add(signInTimeout)
	if sender == nil {
		return pluginapi.AuthLoginStartResponse{
			Provider:  credentialProvider,
			URL:       signInPageURL,
			State:     loginState(expires, nonce),
			ExpiresAt: expires.UTC(),
		}, nil
	}
	device, err := requestDeviceCode(sender)
	if err != nil {
		return out, err
	}
	deadline := now.Add(signInTimeout)
	if device.ExpiresIn > 0 {
		deadline = now.Add(time.Duration(device.ExpiresIn) * time.Second)
		expires = deadline.Add(signInGrace)
	} else {
		expires = deadline
	}
	state := loginState(expires, nonce)
	url := absoluteSignInURL(firstNonEmpty(device.VerificationURIComplete, device.VerificationURI))
	if url == "" {
		return out, errors.New("OpenCode sign-in returned no verification URL")
	}
	interval := time.Duration(device.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	flow := &deviceFlow{deviceCode: device.DeviceCode, userCode: device.UserCode, verificationURL: url, interval: interval, deadline: deadline}
	deviceFlowsMu.Lock()
	deviceFlows[state] = flow
	deviceFlowsMu.Unlock()
	// A panel in a phone WebView is often navigated to the sign-in page (or
	// frozen in the background) while the user approves in a browser, so no
	// poll ever comes back. The watcher finishes the flow and saves the
	// credential itself; the panel poll below stays as the fast path.
	if _, direct := sender.(cpaSender); direct {
		go watchDeviceFlow(state, flow, directSender{})
		time.AfterFunc(time.Until(expires)+time.Minute, func() { dropDeviceFlow(state) })
	}
	return pluginapi.AuthLoginStartResponse{
		Provider:  credentialProvider,
		URL:       url,
		State:     state,
		ExpiresAt: expires.UTC(),
		Metadata: map[string]any{
			"user_code":    device.UserCode,
			"instructions": "Enter code: " + device.UserCode,
			"interval":     device.Interval,
		},
	}, nil
}

// watchDeviceFlow redeems the device code on its own and writes the finished
// credential into CPA's auth directory. CPA watches that directory, so the
// account appears even though the dialog that started the sign-in is gone.
func watchDeviceFlow(state string, flow *deviceFlow, sender httpSender) {
	interval := flow.interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		wait := time.Until(flow.deadline)
		if wait <= 0 {
			return
		}
		if wait > interval {
			wait = interval
		}
		time.Sleep(wait)
		deviceFlowsMu.Lock()
		live := deviceFlows[state] == flow
		deviceFlowsMu.Unlock()
		if !live {
			return
		}
		if _, done := flow.completed(); done {
			return
		}
		if time.Now().After(flow.deadline) {
			return
		}
		if !flow.beginPoll() {
			continue
		}
		pending, c, err := pollDeviceToken(sender, flow.deviceCode)
		if err != nil {
			flow.endPoll(nil, err.Error())
			if terminalDeviceError(err) {
				return
			}
			continue
		}
		if pending {
			flow.endPoll(nil, "")
			continue
		}
		if c.Email == "" {
			c.Email = resolveAccountEmail(sender, c.Access)
		}
		flow.endPoll(&c, "")
		_, _ = writeDeviceAuthFile(c)
		return
	}
}

// terminalDeviceError reports a device answer that retrying cannot fix: the
// code was denied or expired. Transport errors keep retrying until the code's
// deadline so a phone that loses the network for a moment still signs in.
func terminalDeviceError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{"access_denied", "expired_token", "invalid_grant", "invalid_client", "invalid_device", "unsupported_grant_type"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func dropDeviceFlow(state string) {
	deviceFlowsMu.Lock()
	delete(deviceFlows, state)
	deviceFlowsMu.Unlock()
}

// absoluteSignInURL turns the device flow's verification link into the full
// https URL the panel opens. OpenCode Console answers a path such as
// /console/device?user_code=..., which is relative to opencode.ai.
func absoluteSignInURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		return raw
	}
	if strings.HasPrefix(raw, "/") {
		return "https://opencode.ai" + raw
	}
	return consoleBaseURL + "/" + raw
}

// deviceCodeResponse is OpenCode Console's answer to a device authorization
// request.
type deviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	Interval                int    `json:"interval"`
	ExpiresIn               int    `json:"expires_in"`
}

// requestDeviceCode asks OpenCode Console for a device code, exactly as the
// OpenCode client does.
func requestDeviceCode(sender httpSender) (deviceCodeResponse, error) {
	var device deviceCodeResponse
	body, _ := json.Marshal(map[string]any{"client_id": refreshClientID, "supports_org_scope": true})
	resp, err := sender.Do(pluginapi.HTTPRequest{
		Method: http.MethodPost,
		URL:    deviceCodeEndpoint,
		Headers: http.Header{
			"Accept":       {"application/json"},
			"Content-Type": {"application/json"},
			"User-Agent":   {userAgent(currentVersion(sender))},
		},
		Body: body,
	})
	if err != nil {
		return device, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return device, fmt.Errorf("OpenCode sign-in refused (HTTP %d)", resp.StatusCode)
	}
	if json.Unmarshal(resp.Body, &device) != nil || strings.TrimSpace(device.DeviceCode) == "" {
		return device, errors.New("OpenCode sign-in returned no device code")
	}
	return device, nil
}

// pollDeviceToken checks one device authorization. It reports pending when the
// user has not approved the code yet.
func pollDeviceToken(sender httpSender, deviceCode string) (pending bool, c credential, err error) {
	body, _ := json.Marshal(map[string]any{
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
		"device_code": deviceCode,
		"client_id":   refreshClientID,
	})
	resp, err := sender.Do(pluginapi.HTTPRequest{
		Method: http.MethodPost,
		URL:    deviceTokenEndpoint,
		Headers: http.Header{
			"Accept":       {"application/json"},
			"Content-Type": {"application/json"},
			"User-Agent":   {userAgent(currentVersion(sender))},
		},
		Body: body,
	})
	if err != nil {
		return false, credential{}, err
	}
	var answer struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresIn        int64  `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if json.Unmarshal(resp.Body, &answer) != nil {
		return false, credential{}, errors.New("OpenCode sign-in returned an invalid answer")
	}
	if strings.TrimSpace(answer.AccessToken) != "" {
		next := credential{Type: "oauth", Access: strings.TrimSpace(answer.AccessToken), Refresh: strings.TrimSpace(answer.RefreshToken)}
		if answer.ExpiresIn > 0 {
			next.Expires = time.Now().UnixMilli() + answer.ExpiresIn*1000
		}
		return false, next, nil
	}
	switch answer.Error {
	case "authorization_pending", "slow_down":
		return true, credential{}, nil
	case "":
		return false, credential{}, fmt.Errorf("OpenCode sign-in refused (HTTP %d)", resp.StatusCode)
	default:
		message := answer.Error
		if answer.ErrorDescription != "" {
			message += ": " + answer.ErrorDescription
		}
		return false, credential{}, fmt.Errorf("OpenCode sign-in failed: %s", message)
	}
}

// resolveAccountEmail asks for the signed-in account's email, retrying once so
// a single hiccup does not leave the credential named by a token hash. The
// lookup is best effort: a failure keeps the generic label.
func resolveAccountEmail(sender httpSender, access string) string {
	if email := fetchAccountEmail(sender, access); email != "" {
		return email
	}
	time.Sleep(500 * time.Millisecond)
	return fetchAccountEmail(sender, access)
}

func deviceLoginPending(flow *deviceFlow) pluginapi.AuthLoginPollResponse {
	return pluginapi.AuthLoginPollResponse{
		Status:  pluginapi.AuthLoginStatusPending,
		Message: "Waiting for OpenCode approval on " + flow.verificationURL + " (code " + flow.userCode + ")",
	}
}

func deviceLoginSuccess(c credential) pluginapi.AuthLoginPollResponse {
	return pluginapi.AuthLoginPollResponse{
		Status: pluginapi.AuthLoginStatusSuccess,
		Auth:   authFor(c),
	}
}

// fetchAccountEmail reads the signed-in account's email for the credential
// card via OpenCode Console's user endpoint.
func fetchAccountEmail(sender httpSender, access string) string {
	resp, err := sender.Do(pluginapi.HTTPRequest{
		Method: http.MethodGet,
		URL:    consoleBaseURL + "/api/user",
		Headers: http.Header{
			"Accept":        {"application/json"},
			"Authorization": {"Bearer " + access},
			"User-Agent":    {userAgent(currentVersion(sender))},
		},
	})
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	var user struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(resp.Body, &user) != nil {
		return ""
	}
	return strings.TrimSpace(user.Email)
}

// loginEntry accepts the entry a panel names. An empty provider is a host that
// knows only the plugin key; the store identifier is not a login entry.
func loginEntry(provider string) error {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", credentialProvider, legacyCredentialProvider, pluginStoreID, legacyPluginStoreID:
		return nil
	default:
		return fmt.Errorf("unknown login entry: use %s", credentialProvider)
	}
}

// newNonce is the random part of a login state.
func newNonce() ([]byte, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

func loginState(expires time.Time, nonce []byte) string {
	return loginStatePrefix + strconv.FormatInt(expires.Unix(), 10) + "." + hex.EncodeToString(nonce)
}

// parseLoginState reads a state this plugin minted, and reports whether it is
// still inside its window.
func parseLoginState(state string, now time.Time) (time.Time, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(state), loginStatePrefix)
	if !ok {
		return time.Time{}, false
	}
	at, nonce, ok := strings.Cut(rest, ".")
	if !ok || len(nonce) != 32 {
		return time.Time{}, false
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseInt(at, 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}, false
	}
	expires := time.Unix(seconds, 0).UTC()
	if now.After(expires) {
		return time.Time{}, false
	}
	return expires, true
}

// pollLogin answers the personal OAuth credential from the running device flow,
// or from a local OpenCode token when a host has no transport.
func pollLogin(req pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pollLoginWithSender(req, nil)
}

func pollLoginWithSender(req pluginapi.AuthLoginPollRequest, sender httpSender) (pluginapi.AuthLoginPollResponse, error) {
	deviceFlowsMu.Lock()
	flow, hasFlow := deviceFlows[req.State]
	deviceFlowsMu.Unlock()
	// A flow finished by the background watcher answers even after the state
	// window closed: the user may approve long after the dialog went away.
	if hasFlow {
		if c, ok := flow.completed(); ok {
			dropDeviceFlow(req.State)
			return deviceLoginSuccess(c), nil
		}
	}
	if _, ok := parseLoginState(req.State, time.Now()); !ok {
		dropDeviceFlow(req.State)
		return pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusError,
			Message: "OpenCode Zen sign-in expired; start a new sign-in",
		}, nil
	}
	if sender != nil && hasFlow {
		if !flow.beginPoll() {
			if c, ok := flow.completed(); ok {
				dropDeviceFlow(req.State)
				return deviceLoginSuccess(c), nil
			}
			return deviceLoginPending(flow), nil
		}
		pending, c, err := pollDeviceToken(sender, flow.deviceCode)
		if err != nil {
			flow.endPoll(nil, err.Error())
			return pluginapi.AuthLoginPollResponse{
				Status:  pluginapi.AuthLoginStatusError,
				Message: err.Error(),
			}, nil
		}
		if pending {
			flow.endPoll(nil, "")
			return deviceLoginPending(flow), nil
		}
		if c.Email == "" {
			c.Email = resolveAccountEmail(sender, c.Access)
		}
		flow.endPoll(&c, "")
		dropDeviceFlow(req.State)
		_, _ = writeDeviceAuthFile(c)
		return deviceLoginSuccess(c), nil
	}
	c, _, ok := loadLocalCredential()
	if !ok {
		c, _, ok = scanAuthDir()
	}
	if !ok || !c.valid() {
		return pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusPending,
			Message: "Waiting for OpenCode sign-in approval",
		}, nil
	}
	if sender != nil && c.expiring(time.Now()) && c.Refresh != "" {
		if refreshed, err := refreshCredentialToken(sender, c); err == nil {
			c = refreshed
		}
	}
	return pluginapi.AuthLoginPollResponse{
		Status: pluginapi.AuthLoginStatusSuccess,
		Auth:   authFor(c),
	}, nil
}

// refreshCredential renews the personal credential when it carries a refresh
// token, or re-reads the current token from OpenCode's auth file.
func refreshCredential(req pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	return refreshCredentialWithSender(req, nil)
}

func refreshCredentialWithSender(req pluginapi.AuthRefreshRequest, sender httpSender) (pluginapi.AuthRefreshResponse, error) {
	c, err := resolveCredential(req.StorageJSON, sender)
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, pluginabi.NewError("reauth_required", "invalid OpenCode Zen credential; sign in again", http.StatusUnauthorized)
	}
	raw, _ := json.Marshal(c)
	label := firstNonEmpty(c.Email, authLabel)
	metadata := refreshMetadata(req, c)
	metadata["email"] = label
	metadata["type"] = credentialProvider
	metadata["oauth_provider"] = credentialProvider
	next := noRefreshAfter()
	if expires := c.normalizedExpires(); expires > 0 {
		next = time.UnixMilli(expires - 5*60_000).UTC()
	}
	id := firstNonEmpty(req.AuthID, authIDFor(c))
	return pluginapi.AuthRefreshResponse{
		Auth: pluginapi.AuthData{
			Provider:         credentialProvider,
			ID:               id,
			FileName:         id,
			Label:            label,
			StorageJSON:      raw,
			Metadata:         metadata,
			NextRefreshAfter: next,
		},
		NextRefreshAfter: next,
	}, nil
}

// parseAuth recognizes auth files this plugin or its predecessor persisted, so
// an existing personal token keeps working after the plugin id and provider key
// became opencode-zen-free-oauth.
func parseAuth(req pluginapi.AuthParseRequest) pluginapi.AuthParseResponse {
	if err := loginEntry(req.Provider); err != nil {
		return pluginapi.AuthParseResponse{}
	}
	var persisted struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(req.RawJSON, &persisted) != nil {
		return pluginapi.AuthParseResponse{}
	}
	legacy := persisted.Type == legacyCredentialProvider
	if persisted.Type != credentialProvider && !legacy {
		return pluginapi.AuthParseResponse{}
	}
	c, err := readCredential(req.RawJSON)
	if err != nil {
		return pluginapi.AuthParseResponse{}
	}
	name := req.FileName
	if name == "" {
		name = req.Path
	}
	if name == "" {
		name = authIDFor(c)
	}
	a := authFor(c)
	a.ID = name
	a.FileName = req.FileName
	// Keep a personal auth file byte-for-byte: the same JSON object also holds
	// the host-managed metadata the management API writes (note, prefix,
	// priority, and the rest). A legacy public file is migrated to the personal
	// token, so the next reload does not fall back to the old shared key; a
	// legacy provider type is rewritten to the new provider key.
	if !legacy {
		if stored, ok := parseCredentialObject(req.RawJSON); ok && stored.valid() {
			a.StorageJSON = append([]byte(nil), req.RawJSON...)
		} else {
			raw, _ := json.Marshal(c)
			a.StorageJSON = raw
		}
	} else {
		c.Type = "oauth"
		raw, _ := json.Marshal(c)
		a.StorageJSON = raw
	}
	a.Metadata = persistedMetadata(req.RawJSON, c)
	label := firstNonEmpty(c.Email, authLabel)
	a.Label = label
	a.Metadata["email"] = label
	a.Metadata["type"] = credentialProvider
	a.Metadata["oauth_provider"] = credentialProvider
	return pluginapi.AuthParseResponse{Handled: true, Auth: a}
}

// persistedMetadata returns the host-managed fields of an auth file: everything
// the management API writes next to the credential (note, prefix, priority,
// proxy_url, headers, excluded models, model aliases, request retry, ...). CPA
// rebuilds the runtime record from this map on every reload, so a parser that
// answers with identity keys alone makes those fields read back as unpersisted.
//
// The credential's own fields are removed: they are carried by StorageJSON, and
// the host merges metadata over storage when it saves, so echoing them here
// would let a value captured at parse time overwrite a refreshed credential.
func persistedMetadata(raw []byte, own any) map[string]any {
	var metadata map[string]any
	if json.Unmarshal(raw, &metadata) != nil || metadata == nil {
		return make(map[string]any)
	}
	for _, key := range credentialJSONKeys(own) {
		delete(metadata, key)
	}
	return metadata
}

// refreshMetadata carries the host-managed fields through a token refresh. CPA
// saves the record returned here over the persisted file and treats a field the
// refresh omits as deleted, so dropping the note (or prefix, priority, ...)
// would erase it from the credential. The runtime map wins; fields only the
// file still holds fill the gaps.
func refreshMetadata(req pluginapi.AuthRefreshRequest, own any) map[string]any {
	metadata := make(map[string]any, len(req.Metadata))
	for key, value := range req.Metadata {
		metadata[key] = value
	}
	for key, value := range persistedMetadata(req.StorageJSON, own) {
		if _, exists := metadata[key]; !exists {
			metadata[key] = value
		}
	}
	for _, key := range credentialJSONKeys(own) {
		delete(metadata, key)
	}
	return metadata
}

// credentialJSONKeys lists the JSON names a credential struct owns, so
// persistedMetadata can keep them out of the host-managed map.
func credentialJSONKeys(own any) []string {
	t := reflect.TypeOf(own)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	keys := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		keys = append(keys, name)
	}
	return keys
}
