package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	utls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Zen's free gateway fingerprints the TLS handshake as well as the HTTP
// request. The very same bytes sent over Go's (or Node's) TLS stack are
// answered with 429 FreeUsageLimitError, while the ClientHello opencode-cli.exe
// (Bun) sends is served normally. This is that ClientHello.
func bunClientHelloSpec() utls.ClientHelloSpec {
	return utls.ClientHelloSpec{
		CipherSuites: []uint16{
			0x1301, 0x1302, 0x1303, 0xc02b, 0xc02f, 0xc02c, 0xc030,
			0xcca9, 0xcca8, 0xc009, 0xc013, 0xc00a, 0xc014,
			0x009c, 0x009d, 0x002f, 0x0035,
		},
		CompressionMethods: []uint8{0},
		TLSVersMin:         utls.VersionTLS12,
		TLSVersMax:         utls.VersionTLS13,
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.ExtendedMasterSecretExtension{},
			&utls.RenegotiationInfoExtension{},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{
				utls.CurveID(0x11ec), utls.CurveID(0x1d), utls.CurveID(0x17), utls.CurveID(0x18),
			}},
			&utls.SupportedPointsExtension{SupportedPoints: []uint8{0}},
			&utls.SessionTicketExtension{},
			&utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601, 0x0807, 0x0603, 0x0201,
			}},
			&utls.SCTExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{
				{Group: utls.CurveID(0x11ec)},
				{Group: utls.CurveID(0x1d)},
			}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
			&utls.SupportedVersionsExtension{Versions: []uint16{utls.VersionTLS13, utls.VersionTLS12}},
		},
	}
}

func zenHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Hostname()
	}
	return "opencode.ai"
}

func dialZen(rawURL string) (net.Conn, error) {
	host := zenHost(rawURL)
	addr := host + ":443"
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	raw, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	uconn := utls.UClient(raw, &utls.Config{
		ServerName: host,
		NextProtos: []string{"http/1.1"},
	}, utls.HelloCustom)
	spec := bunClientHelloSpec()
	if err := uconn.ApplyPreset(&spec); err != nil {
		raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	if err := uconn.Handshake(); err != nil {
		raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return uconn, nil
}

// writeZenRequest writes the HTTP/1.1 request in the same header order as the
// captured OpenCode Desktop request (as far as the plugin's headers go).
func writeZenRequest(w io.Writer, req pluginapi.HTTPRequest) error {
	u, err := url.Parse(req.URL)
	if err != nil {
		return err
	}
	host := u.Host
	if host == "" {
		host = "opencode.ai"
	}
	path := u.RequestURI()
	var b bytes.Buffer
	b.WriteString(req.Method + " " + path + " HTTP/1.1\r\n")
	order := []string{
		"Authorization", "Content-Encoding", "Content-Type", "User-Agent",
		"X-Opencode-Client", "X-Opencode-Session", "Accept",
	}
	written := make(map[string]bool, len(order))
	for _, name := range order {
		for _, value := range req.Headers.Values(name) {
			b.WriteString(name + ": " + value + "\r\n")
		}
		written[http.CanonicalHeaderKey(name)] = true
	}
	for name, values := range req.Headers {
		canonical := http.CanonicalHeaderKey(name)
		switch canonical {
		case "Host", "Content-Length", "Connection", "Accept-Encoding":
			continue
		}
		if written[canonical] {
			continue
		}
		for _, value := range values {
			b.WriteString(canonical + ": " + value + "\r\n")
		}
	}
	b.WriteString("Host: " + host + "\r\n")
	b.WriteString("Content-Length: " + strconv.Itoa(len(req.Body)) + "\r\n")
	b.WriteString("Connection: keep-alive\r\n")
	b.WriteString("\r\n")
	b.Write(req.Body)
	_, err = w.Write(b.Bytes())
	return err
}

func isZenChatURL(rawURL string) bool {
	return strings.HasPrefix(rawURL, zenChatBase+zenChatPath)
}

// doZenChat sends one non-streaming chat request over the Bun-shaped TLS
// connection. The body is still streamed by Zen, so it is read to the end here
// and handed to aggregateStream by execute.
func doZenChat(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	var out pluginapi.HTTPResponse
	conn, err := dialZen(req.URL)
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Minute))
	if err := writeZenRequest(conn, req); err != nil {
		return out, &transportError{cause: err.Error()}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: req.Method})
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	out.StatusCode = resp.StatusCode
	out.Headers = resp.Header
	out.Body = body
	return out, nil
}

// localStream is an upstream response body read from a direct uTLS connection
// and fed to the existing host-stream pump interface.
type localStream struct {
	chunks  chan hostReadResponse
	closed  chan struct{}
	once    sync.Once
	closeFn func()
}

var (
	localStreamMu  sync.Mutex
	localStreams   = map[string]*localStream{}
	localStreamSeq uint64
)

func registerLocalStream(ls *localStream) string {
	id := fmt.Sprintf("zen-stream-%d", atomic.AddUint64(&localStreamSeq, 1))
	localStreamMu.Lock()
	localStreams[id] = ls
	localStreamMu.Unlock()
	return id
}

func lookupLocalStream(id string) *localStream {
	localStreamMu.Lock()
	ls := localStreams[id]
	localStreamMu.Unlock()
	return ls
}

func closeLocalStream(id string) bool {
	localStreamMu.Lock()
	ls := localStreams[id]
	delete(localStreams, id)
	localStreamMu.Unlock()
	if ls == nil {
		return false
	}
	ls.once.Do(func() {
		close(ls.closed)
		if ls.closeFn != nil {
			ls.closeFn()
		}
	})
	return true
}

// openZenStream opens the upstream chat stream over the Bun-shaped TLS
// connection and exposes its body through the local stream registry.
func openZenStream(req pluginapi.HTTPRequest) (hostStreamResponse, error) {
	var out hostStreamResponse
	conn, err := dialZen(req.URL)
	if err != nil {
		return out, &transportError{cause: err.Error()}
	}
	if err := writeZenRequest(conn, req); err != nil {
		conn.Close()
		return out, &transportError{cause: err.Error()}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: req.Method})
	if err != nil {
		conn.Close()
		return out, &transportError{cause: err.Error()}
	}
	ls := &localStream{
		chunks: make(chan hostReadResponse, 16),
		closed: make(chan struct{}),
		closeFn: func() {
			resp.Body.Close()
			conn.Close()
		},
	}
	id := registerLocalStream(ls)
	go func() {
		defer close(ls.chunks)
		buf := make([]byte, 32*1024)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				item := hostReadResponse{Payload: append([]byte(nil), buf[:n]...), Done: rerr == io.EOF}
				select {
				case ls.chunks <- item:
				case <-ls.closed:
					return
				}
				if rerr == io.EOF {
					return
				}
			}
			if rerr != nil {
				if rerr == io.EOF {
					select {
					case ls.chunks <- hostReadResponse{Done: true}:
					case <-ls.closed:
					}
				} else {
					select {
					case ls.chunks <- hostReadResponse{Error: rerr.Error()}:
					case <-ls.closed:
					}
				}
				return
			}
		}
	}()
	out.StatusCode = resp.StatusCode
	out.Headers = resp.Header
	out.StreamID = id
	return out, nil
}
