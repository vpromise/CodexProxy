package helps

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	tls "github.com/refraction-networking/utls"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/claude"
	internalcache "github.com/router-for-me/CLIProxyAPI/v7/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/httpwire"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"
)

// utlsRoundTripper implements http.RoundTripper using a Chrome fingerprint for
// providers that require browser-like TLS. The HTTP version follows ALPN. Each
// request gets a dedicated connection that is closed with the response body.
type utlsRoundTripper struct {
	dialer proxy.Dialer
}

type closeConnectionBody struct {
	io.ReadCloser
	closeConnection func() error
	once            sync.Once
	err             error
}

func (b *closeConnectionBody) Close() error {
	if b == nil {
		return nil
	}
	b.once.Do(func() {
		var errConnection error
		if b.closeConnection != nil {
			errConnection = b.closeConnection()
		}
		var errBody error
		if b.ReadCloser != nil {
			errBody = b.ReadCloser.Close()
		}
		b.err = errors.Join(errBody, errConnection)
	})
	return b.err
}

func newUtlsRoundTripper(proxyURL string) http.RoundTripper {
	var dialer proxy.Dialer = proxy.Direct
	if proxyURL != "" {
		proxyDialer, mode, errBuild := proxyutil.BuildDialer(proxyURL)
		if errBuild != nil {
			return claudeTransportError{err: fmt.Errorf("utls: configure proxy dialer %q: %w", proxyutil.Redact(proxyURL), errBuild)}
		} else if mode != proxyutil.ModeInherit && proxyDialer != nil {
			dialer = proxyDialer
		}
	}
	return &utlsRoundTripper{dialer: dialer}
}

func (t *utlsRoundTripper) createConnection(ctx context.Context, host, addr string) (*tls.UConn, error) {
	contextDialer, ok := t.dialer.(proxy.ContextDialer)
	if !ok {
		return nil, fmt.Errorf("utls: dialer does not support context cancellation")
	}
	conn, errDial := contextDialer.DialContext(ctx, "tcp", addr)
	if errDial != nil {
		return nil, fmt.Errorf("utls: dial upstream: %w", errDial)
	}

	tlsConfig := &tls.Config{ServerName: host}
	tlsConn := tls.UClient(conn, tlsConfig, tls.HelloChrome_Auto)

	if errHandshake := tlsConn.HandshakeContext(ctx); errHandshake != nil {
		if errors.Is(errHandshake, context.Canceled) || errors.Is(errHandshake, context.DeadlineExceeded) {
			return nil, fmt.Errorf("utls: TLS handshake: %w", errHandshake)
		}
		if errClose := conn.Close(); errClose != nil {
			return nil, fmt.Errorf("utls: TLS handshake: %w; close connection: %v", errHandshake, errClose)
		}
		return nil, fmt.Errorf("utls: TLS handshake: %w", errHandshake)
	}

	return tlsConn, nil
}

func (t *utlsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	hostname := req.URL.Hostname()
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	addr := net.JoinHostPort(hostname, port)

	tlsConn, err := t.createConnection(req.Context(), hostname, addr)
	if err != nil {
		return nil, err
	}
	return roundTripUtlsConnection(req, tlsConn)
}

// roundTripUtlsConnection selects the HTTP protocol before sending the request.
// Empty ALPN is HTTP/1.1, including when a TLS-inspecting proxy omits ALPN.
func roundTripUtlsConnection(req *http.Request, tlsConn *tls.UConn) (*http.Response, error) {
	closeConnection := func() error {
		// The HTTP/1.1 transport may already have closed its non-pooled
		// connection after reading the response or canceling the request.
		if errClose := tlsConn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			return errClose
		}
		return nil
	}
	var resp *http.Response
	var err error
	switch protocol := tlsConn.ConnectionState().NegotiatedProtocol; protocol {
	case "h2":
		h2Conn, errClientConn := (&http2.Transport{}).NewClientConn(tlsConn)
		if errClientConn != nil {
			err = fmt.Errorf("utls: initialize HTTP/2 connection: %w", errClientConn)
			break
		}
		closeConnection = h2Conn.Close
		resp, err = h2Conn.RoundTrip(req)
	case "", "http/1.1":
		// Reuse the already-handshaken uTLS connection. A fresh, non-pooling
		// transport retains net/http's cancellation and request-body handling
		// without changing the TLS fingerprint or redialing through another path.
		transport := &http.Transport{
			DisableKeepAlives: true,
			DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
				return tlsConn, nil
			},
		}
		resp, err = transport.RoundTrip(req)
		transport.CloseIdleConnections()
	default:
		err = fmt.Errorf("utls: unsupported negotiated protocol %q", protocol)
	}
	if err != nil {
		if errClose := closeConnection(); errClose != nil {
			log.Debugf("utls: close connection after round trip failure: %v", errClose)
		}
		return nil, err
	}
	if resp == nil {
		if errClose := closeConnection(); errClose != nil {
			log.Debugf("utls: close connection after empty response: %v", errClose)
		}
		return nil, fmt.Errorf("utls: upstream returned an empty response")
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	resp.Body = &closeConnectionBody{
		ReadCloser:      resp.Body,
		closeConnection: closeConnection,
	}
	return resp, nil
}

// claudeCodeSessionCacheCapacity bounds the per-transport TLS session cache for
// the Anthropic inference plane.
const claudeCodeSessionCacheCapacity = 32

// newClaudeCodeTLSConfig builds the uTLS config for one inference-plane dial.
//
// OmitEmptyPsk keeps the pre_shared_key extension silent until a session is
// cached, so an unresumed ClientHello stays byte-identical to the captured
// native handshake. PreferSkipResumptionOnNilExtension turns uTLS's HelloCustom
// "resume without the matching extension" panic into a skipped resumption.
func newClaudeCodeTLSConfig(host string, sessionCache tls.ClientSessionCache) *tls.Config {
	return &tls.Config{
		ServerName:                         host,
		ClientSessionCache:                 sessionCache,
		OmitEmptyPsk:                       true,
		PreferSkipResumptionOnNilExtension: true,
	}
}

// claudeRenegotiationInfoExt emits the registered renegotiation_info extension
// 0xff01 with an empty renegotiated_connection vector, as captured from Bun.
//
// Embedding UtlsGREASEExtension borrows its unexported writeToUConn method
// (required by the TLSExtension write path, unimplementable from another
// package); the type switch `case *UtlsGREASEExtension` in utls's ApplyPreset
// re-greasing loop does not match this wrapper type, so Value is never
// rewritten. Len/Read are overridden to pin the exact bytes.
type claudeRenegotiationInfoExt struct {
	tls.UtlsGREASEExtension
}

func (e *claudeRenegotiationInfoExt) Len() int { return 5 }

func (e *claudeRenegotiationInfoExt) Read(p []byte) (int, error) {
	if len(p) < 5 {
		return 0, errors.New("claudeRenegotiationInfoExt: short buffer")
	}
	copy(p, []byte{0xff, 0x01, 0x00, 0x01, 0x00})
	return 5, io.EOF
}

// ML-DSA TLS 1.3 signature scheme codepoints (IANA TLS SignatureScheme registry),
// offered by BoringSSL in native Claude Code 2.1.351 (Bun 1.5.0). uTLS v1.8.2
// does not define named constants for them.
const (
	tlsSignatureSchemeMLDSA44 tls.SignatureScheme = 0x0904
	tlsSignatureSchemeMLDSA65 tls.SignatureScheme = 0x0905
	tlsSignatureSchemeMLDSA87 tls.SignatureScheme = 0x0906
)

// claudeCodeTLSClientHelloSpec reproduces the deterministic ClientHello emitted
// by the native Claude Code 2.1.351 build (Bun 1.5.0, BoringSSL).
// It offers the hybrid post-quantum group X25519MLKEM768 first, sends key
// shares for both X25519MLKEM768 and X25519, and prepends ML-DSA-65/87/44 to
// signature_algorithms. Keep this spec in sync with a fresh native capture
// whenever the advertised Claude Code version changes.
func claudeCodeTLSClientHelloSpec() *tls.ClientHelloSpec {
	return &tls.ClientHelloSpec{
		CipherSuites: []uint16{
			tls.TLS_AES_128_GCM_SHA256,
			tls.TLS_AES_256_GCM_SHA384,
			tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
			tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
			tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_RSA_WITH_AES_128_CBC_SHA,
			tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		},
		CompressionMethods: []uint8{0},
		Extensions: []tls.TLSExtension{
			&tls.SNIExtension{},
			&tls.ExtendedMasterSecretExtension{},
			&claudeRenegotiationInfoExt{},
			&tls.SupportedCurvesExtension{Curves: []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}},
			&tls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&tls.SessionTicketExtension{},
			&tls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
			&tls.StatusRequestExtension{},
			&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
				tlsSignatureSchemeMLDSA65, tlsSignatureSchemeMLDSA87, tlsSignatureSchemeMLDSA44,
				tls.ECDSAWithP256AndSHA256,
				tls.PSSWithSHA256,
				tls.PKCS1WithSHA256,
				tls.ECDSAWithP384AndSHA384,
				tls.PSSWithSHA384,
				tls.PKCS1WithSHA384,
				tls.PSSWithSHA512,
				tls.PKCS1WithSHA512,
				tls.Ed25519,
				tls.ECDSAWithP521AndSHA512,
				tls.PKCS1WithSHA1,
			}},
			&tls.SCTExtension{},
			&tls.KeyShareExtension{KeyShares: []tls.KeyShare{{Group: tls.X25519MLKEM768}, {Group: tls.X25519}}},
			&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
			&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
			// BoringSSL pads only lengths between 0xff and 0x200. The hybrid
			// key share places the measured 2.1.351 hello above that window,
			// so this extension contributes no bytes on the fresh handshake.
			&tls.UtlsPaddingExtension{GetPaddingLen: tls.BoringPaddingStyle},
			// pre_shared_key MUST be the final extension (RFC 8446 4.2.11).
			// It contributes zero bytes until a cached session exists.
			&tls.UtlsPreSharedKeyExtension{},
		},
	}
}

const claudeCodeRoundTripperCacheCapacity = 64

type claudeCodeTransportKey struct {
	Owner    string
	ProxyURL string
	BindIP   string
	Origin   string
}

var claudeCodeRoundTripperCache = internalcache.NewBoundedLRU[claudeCodeTransportKey, http.RoundTripper](
	claudeCodeRoundTripperCacheCapacity,
	func(_ claudeCodeTransportKey, roundTripper http.RoundTripper) {
		if transport, ok := roundTripper.(interface{ CloseIdleConnections() }); ok {
			transport.CloseIdleConnections()
		}
	},
)

var claudeStandardRoundTripperCache = internalcache.NewBoundedLRU[claudeCodeTransportKey, http.RoundTripper](
	claudeCodeRoundTripperCacheCapacity,
	func(_ claudeCodeTransportKey, roundTripper http.RoundTripper) {
		if transport, ok := roundTripper.(interface{ CloseIdleConnections() }); ok {
			transport.CloseIdleConnections()
		}
	},
)

var claudeCodeMessagesHeaderOrder = []string{
	"Accept",
	"Authorization",
	"Content-Type",
	"User-Agent",
	"X-Claude-Code-Session-Id",
	"X-Stainless-Arch",
	"X-Stainless-Lang",
	"X-Stainless-OS",
	"X-Stainless-Package-Version",
	"X-Stainless-Retry-Count",
	"X-Stainless-Runtime",
	"X-Stainless-Runtime-Version",
	"X-Stainless-Timeout",
	"anthropic-beta",
	"anthropic-dangerous-direct-browser-access",
	"anthropic-version",
	"x-api-key",
	"x-app",
	"x-claude-1p-request-class",
	"x-claude-code-agent-type",
	"x-claude-code-compaction",
	"x-claude-code-context-compacted",
	"x-claude-code-prev-tool-durations",
	"x-claude-code-prompt-id",
	"x-claude-code-request-class",
	"x-claude-code-sandy-plover",
	"x-client-request-id",
	"Connection",
	"Host",
	"Accept-Encoding",
	"Content-Length",
}

var claudeCodeCountTokensHeaderOrder = []string{
	"Accept",
	"Authorization",
	"Content-Type",
	"User-Agent",
	"X-Claude-Code-Session-Id",
	"X-Stainless-Arch",
	"X-Stainless-Lang",
	"X-Stainless-OS",
	"X-Stainless-Package-Version",
	"X-Stainless-Retry-Count",
	"X-Stainless-Runtime",
	"X-Stainless-Runtime-Version",
	"anthropic-beta",
	"anthropic-dangerous-direct-browser-access",
	"anthropic-version",
	"x-api-key",
	"x-app",
	"x-claude-code-agent-type",
	"x-claude-code-compaction",
	"x-claude-code-context-compacted",
	"x-claude-code-prev-tool-durations",
	"x-claude-code-prompt-id",
	"x-claude-code-request-class",
	"x-claude-code-sandy-plover",
	"x-client-request-id",
	"Connection",
	"Host",
	"Accept-Encoding",
	"Content-Length",
}

func claudeCodeRequestHeaderOrder(_, requestTarget string) []string {
	if strings.HasPrefix(requestTarget, "/v1/messages/count_tokens") {
		return claudeCodeCountTokensHeaderOrder
	}
	return claudeCodeMessagesHeaderOrder
}

func cachedClaudeCodeRoundTripper(owner, proxyURL, bindIP, origin string, localIP net.IP) http.RoundTripper {
	key := claudeCodeTransportKey{Owner: owner, ProxyURL: proxyURL, BindIP: bindIP, Origin: origin}
	return claudeCodeRoundTripperCache.GetOrAdd(key, func() http.RoundTripper {
		return newClaudeCodeRoundTripper(proxyURL, localIP)
	})
}

func cachedClaudeStandardRoundTripper(owner, proxyURL, bindIP, origin string, localIP net.IP) http.RoundTripper {
	key := claudeCodeTransportKey{Owner: owner, ProxyURL: proxyURL, BindIP: bindIP, Origin: origin}
	return claudeStandardRoundTripperCache.GetOrAdd(key, func() http.RoundTripper {
		return newClaudeStandardRoundTripper(proxyURL, localIP)
	})
}

func newClaudeCodeRoundTripper(proxyURL string, localIP net.IP) http.RoundTripper {
	var dialer proxy.Dialer = proxy.Direct
	if localIP != nil {
		dialer = &net.Dialer{LocalAddr: &net.TCPAddr{IP: append(net.IP(nil), localIP...)}}
	}
	if proxyURL != "" {
		proxyDialer, mode, errBuild := proxyutil.BuildDialerWithBase(proxyURL, dialer)
		if errBuild != nil {
			return claudeTransportError{err: fmt.Errorf("claude tls: configure proxy dialer %q: %w", proxyutil.Redact(proxyURL), errBuild)}
		} else if mode != proxyutil.ModeInherit && proxyDialer != nil {
			dialer = proxyDialer
		}
	}

	return newClaudeCodeRoundTripperWithDialer(dialer)
}

func newClaudeCodeRoundTripperWithDialer(dialer proxy.Dialer) http.RoundTripper {
	// Each cached route owns its connection pool and TLS session cache.
	sessionCache := tls.NewLRUClientSessionCache(claudeCodeSessionCacheCapacity)
	transport := &http.Transport{
		ForceAttemptHTTP2: false,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var (
				conn net.Conn
				err  error
			)
			if contextDialer, ok := dialer.(proxy.ContextDialer); ok {
				conn, err = contextDialer.DialContext(ctx, network, addr)
			} else {
				conn, err = dialer.Dial(network, addr)
			}
			if err != nil {
				return nil, fmt.Errorf("claude tls: dial upstream: %w", err)
			}

			host, _, errSplit := net.SplitHostPort(addr)
			if errSplit != nil {
				if errClose := conn.Close(); errClose != nil {
					log.Debugf("claude tls: close failed connection: %v", errClose)
				}
				return nil, fmt.Errorf("claude tls: split upstream address: %w", errSplit)
			}
			tlsConn := tls.UClient(conn, newClaudeCodeTLSConfig(host, sessionCache), tls.HelloCustom)
			if errPreset := tlsConn.ApplyPreset(claudeCodeTLSClientHelloSpec()); errPreset != nil {
				if errClose := tlsConn.Close(); errClose != nil {
					log.Debugf("claude tls: close connection after preset failure: %v", errClose)
				}
				return nil, fmt.Errorf("claude tls: apply Claude Code ClientHello: %w", errPreset)
			}
			if errHandshake := tlsConn.HandshakeContext(ctx); errHandshake != nil {
				if errClose := tlsConn.Close(); errClose != nil {
					log.Debugf("claude tls: close connection after handshake failure: %v", errClose)
				}
				return nil, fmt.Errorf("claude tls: handshake upstream: %w", errHandshake)
			}
			return httpwire.NewOrderedRequestConn(tlsConn, claudeCodeRequestHeaderOrder), nil
		},
	}
	return transport
}

func newClaudeStandardRoundTripper(proxyURL string, localIP net.IP) http.RoundTripper {
	baseDialer := &net.Dialer{}
	if localIP != nil {
		baseDialer.LocalAddr = &net.TCPAddr{IP: append(net.IP(nil), localIP...)}
	}
	transport, mode, errBuild := proxyutil.BuildHTTPTransportWithBase(proxyURL, baseDialer)
	if errBuild != nil {
		return claudeTransportError{err: fmt.Errorf("claude transport: configure proxy %q: %w", proxyutil.Redact(proxyURL), errBuild)}
	}
	if mode != proxyutil.ModeInherit && transport != nil {
		return transport
	}

	// Inherit keeps the default environment proxy behavior while retaining the
	// credential's local source address for direct and proxy connections.
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok || defaultTransport == nil {
		transport = &http.Transport{}
	} else {
		transport = defaultTransport.Clone()
	}
	transport.DialContext = baseDialer.DialContext
	return transport
}

type claudeTransportError struct{ err error }

func (e claudeTransportError) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, e.err
}

func claudeTransportOwner(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return "anonymous"
	}
	identity := strings.TrimSpace(auth.Index)
	if identity == "" {
		identity = strings.TrimSpace(auth.ID)
	}
	if identity == "" {
		identity = strings.TrimSpace(auth.FileName)
	}
	if identity == "" && auth.Attributes != nil {
		identity = strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource])
	}
	if identity == "" {
		identity = strings.TrimSpace(auth.Clone().EnsureIndex())
	}
	if identity == "" {
		return "anonymous"
	}
	sum := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", sum[:16])
}

func claudeBindIP(auth *cliproxyauth.Auth) (string, net.IP, error) {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return "", nil, nil
	}
	var raw string
	for _, key := range []string{"bind_ip", "bind-ip"} {
		if auth.Attributes != nil {
			raw = strings.TrimSpace(auth.Attributes[key])
		}
		if raw == "" {
			raw = strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, key))
		}
		if raw != "" {
			break
		}
	}
	if raw == "" {
		return "", nil, nil
	}
	parsed := net.ParseIP(raw)
	if parsed == nil || parsed.IsUnspecified() {
		return "", nil, fmt.Errorf("claude transport: invalid bind IP %q", raw)
	}
	canonical := parsed.String()
	return canonical, parsed, nil
}

func claudeTransportOrigin(auth *cliproxyauth.Auth) string {
	raw := ""
	if auth != nil {
		if auth.Attributes != nil {
			raw = strings.TrimSpace(auth.Attributes["base_url"])
		}
		if raw == "" {
			raw = strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "base_url"))
		}
	}
	if raw == "" {
		raw = "https://api.anthropic.com"
	}
	parsed, errParse := url.Parse(raw)
	if errParse != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		sum := sha256.Sum256([]byte(raw))
		return fmt.Sprintf("invalid:%x", sum[:8])
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	port := parsed.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host
}

// fallbackRoundTripper uses provider-specific TLS fingerprints for protected
// HTTPS hosts and falls back to the standard transport for all other requests.
type fallbackRoundTripper struct {
	anthropic http.RoundTripper
	chrome    http.RoundTripper
	fallback  http.RoundTripper
}

func (f *fallbackRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if IsAnthropicUpstreamURL(req.URL) {
		return f.anthropic.RoundTrip(req)
	}
	if req.URL.Scheme == "https" && strings.EqualFold(req.URL.Hostname(), "chatgpt.com") {
		return f.chrome.RoundTrip(req)
	}
	return f.fallback.RoundTrip(req)
}

// NewUtlsHTTPClient creates an HTTP client using provider-specific TLS
// fingerprints for protected hosts. It uses Claude Code's Node/OpenSSL profile
// for Anthropic and a Chrome profile for ChatGPT, with a standard-transport
// fallback for other hosts.
func NewUtlsHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) *http.Client {
	if err := cliproxyauth.ValidateConsoleCredential(ctx, cfg, auth); err != nil {
		return &http.Client{Transport: claudeTransportError{err: err}}
	}
	if client, bound := newPoolUtlsHTTPClient(ctx, auth, timeout); bound {
		return client
	}
	var proxyURL string
	if auth != nil {
		proxyURL = strings.TrimSpace(auth.ProxyURL)
	}
	if proxyURL == "" && cfg != nil {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}

	var ctxRoundTripper http.RoundTripper
	if ctx != nil {
		ctxRoundTripper, _ = ctx.Value("cliproxy.roundtripper").(http.RoundTripper)
	}

	bindIP, localIP, errBindIP := claudeBindIP(auth)
	if errBindIP != nil {
		client := &http.Client{Transport: claudeTransportError{err: errBindIP}}
		if timeout > 0 {
			client.Timeout = timeout
		}
		return client
	}
	owner := claudeTransportOwner(auth)
	origin := claudeTransportOrigin(auth)
	var chromeRT http.RoundTripper = newUtlsRoundTripper(proxyURL)
	var anthropicRT http.RoundTripper = cachedClaudeCodeRoundTripper(owner, proxyURL, bindIP, origin, localIP)
	var standardTransport http.RoundTripper = cachedClaudeStandardRoundTripper(owner, proxyURL, bindIP, origin, localIP)
	if proxyURL == "" && ctxRoundTripper != nil && bindIP == "" {
		chromeRT = ctxRoundTripper
		anthropicRT = ctxRoundTripper
		standardTransport = ctxRoundTripper
	}

	client := &http.Client{
		Transport: &fallbackRoundTripper{
			anthropic: anthropicRT,
			chrome:    chromeRT,
			fallback:  standardTransport,
		},
	}
	if timeout > 0 {
		client.Timeout = timeout
	}
	return client
}
