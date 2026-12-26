package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/net/proxy"
)

const zenDialTimeout = 15 * time.Second

// hostProxyState is CPA's global proxy, as the last request that carried the
// host configuration reported it.
var hostProxyState struct {
	sync.RWMutex
	url string
}

func setHostProxy(raw string) {
	hostProxyState.Lock()
	hostProxyState.url = strings.TrimSpace(raw)
	hostProxyState.Unlock()
}

func hostProxy() string {
	hostProxyState.RLock()
	defer hostProxyState.RUnlock()
	return hostProxyState.url
}

// credentialProxy is the proxy_url of one credential, "" when it names none.
func credentialProxy(metadata map[string]any, storageJSON []byte) string {
	if value, _ := metadata["proxy_url"].(string); strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	var stored struct {
		ProxyURL string `json:"proxy_url"`
	}
	if json.Unmarshal(storageJSON, &stored) != nil {
		return ""
	}
	return strings.TrimSpace(stored.ProxyURL)
}

// effectiveProxy applies CPA's own order: the credential's proxy, then the
// global one.
func effectiveProxy(credentialProxy string) string {
	return firstNonEmpty(credentialProxy, hostProxy())
}

// doThroughProxy sends one ordinary request through a credential's proxy. The
// host's HTTP callback does not know the credential, so it cannot do this.
func doThroughProxy(req pluginapi.HTTPRequest, proxyURL string) (pluginapi.HTTPResponse, error) {
	var out pluginapi.HTTPResponse
	httpReq, err := http.NewRequest(req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	if req.Headers != nil {
		httpReq.Header = req.Headers.Clone()
	}
	client := &http.Client{
		Timeout: time.Minute,
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				return dialThrough(proxyURL, addr)
			},
			ForceAttemptHTTP2: true,
			DisableKeepAlives: true,
		},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	return pluginapi.HTTPResponse{StatusCode: resp.StatusCode, Headers: resp.Header, Body: body}, nil
}

// dialThrough opens a TCP connection to addr, through proxyURL when it names a
// proxy. A setting that cannot be used is an error, never a direct connection.
// Errors leave the URL out because it can carry a password.
func dialThrough(proxyURL, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), zenDialTimeout)
	defer cancel()
	dialer := &net.Dialer{KeepAlive: 30 * time.Second}
	switch strings.ToLower(proxyURL) {
	case "", "direct", "none":
		return dialer.DialContext(ctx, "tcp", addr)
	}
	u, err := url.Parse(proxyURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("invalid proxy URL")
	}
	switch u.Scheme {
	case "http", "https":
		return dialConnect(ctx, dialer, u, addr)
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			password, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: password}
		}
		socks, err := proxy.SOCKS5("tcp", proxyAddr(u), auth, dialer)
		if err != nil {
			return nil, err
		}
		return socks.(proxy.ContextDialer).DialContext(ctx, "tcp", addr)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
}

func proxyAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	if port == "" {
		port = "1080"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// dialConnect opens an HTTP CONNECT tunnel to addr.
func dialConnect(ctx context.Context, dialer *net.Dialer, u *url.URL, addr string) (net.Conn, error) {
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr(u))
	if err != nil {
		return nil, fmt.Errorf("dial proxy: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if u.Scheme == "https" {
		conn = tls.Client(conn, &tls.Config{ServerName: u.Hostname(), NextProtos: []string{"http/1.1"}})
	}
	if err := requestTunnel(conn, u.User, addr); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func requestTunnel(conn net.Conn, user *url.Userinfo, addr string) error {
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: addr}, Host: addr, Header: http.Header{}}
	if user != nil {
		password, _ := user.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	if err := req.Write(conn); err != nil {
		return fmt.Errorf("proxy CONNECT: %w", err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return fmt.Errorf("proxy CONNECT: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("proxy CONNECT answered %s", resp.Status)
	}
	// The TLS client speaks first, so nothing may follow the proxy's answer yet.
	if reader.Buffered() > 0 {
		return errors.New("proxy CONNECT sent unexpected data")
	}
	return nil
}
