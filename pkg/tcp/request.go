package tcp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
)

type tlsPolicy struct {
	insecureOrigin string
}

// Do - http.Client with support Digest Authorization
func Do(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if _, hasPolicy := ctx.Value(tlsPolicyKey).(tlsPolicy); !hasPolicy {
		var policy tlsPolicy
		if req.URL.Scheme == "httpx" {
			req.URL.Scheme = "https"
			policy.insecureOrigin = originKey(req.URL)
		} else if req.URL.Scheme == "https" && IsIP(req.URL.Hostname()) {
			policy.insecureOrigin = originKey(req.URL)
		}
		ctx = context.WithValue(ctx, tlsPolicyKey, policy)
	} else if req.URL.Scheme == "httpx" {
		req.URL.Scheme = "https"
	}

	origOrigin := originKey(req.URL)
	if _, hasCredOrigin := ctx.Value(credOriginKey).(string); !hasCredOrigin {
		ctx = context.WithValue(ctx, credOriginKey, origOrigin)
	}
	req = req.WithContext(ctx)

	user := req.URL.User

	// Hikvision won't answer on Basic auth with any headers
	if strings.HasPrefix(req.URL.Path, "/ISAPI/") {
		req.URL.User = nil
	}

	c := defaultClient()

	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}

	if res.StatusCode == http.StatusUnauthorized && user != nil &&
		res.Request != nil && originKey(res.Request.URL) == origOrigin {
		auth := res.Header.Get("WWW-Authenticate")
		if !strings.HasPrefix(auth, "Digest") {
			Close(res)
			return nil, errors.New("unsupported auth: " + auth)
		}

		// If the challenged request retained a body, it must be replayable via GetBody.
		// Requests downgraded to GET (e.g. via 302/303) have no body and must not
		// regain the original request's body.
		var retryBody io.ReadCloser
		if res.Request.Body != nil && res.Request.Body != http.NoBody {
			if res.Request.GetBody == nil {
				return res, nil
			}
			retryBody, err = res.Request.GetBody()
			if err != nil {
				Close(res)
				return nil, err
			}
		}

		Close(res)

		realm := Between(auth, `realm="`, `"`)
		nonce := Between(auth, `nonce="`, `"`)
		qop := Between(auth, `qop="`, `"`)

		username := user.Username()
		password, _ := user.Password()
		ha1 := HexMD5(username, realm, password)

		retryReq := res.Request.Clone(req.Context())
		retryReq.Body = retryBody
		uri := retryReq.URL.RequestURI()
		ha2 := HexMD5(retryReq.Method, uri)

		var header string

		switch qop {
		case "":
			response := HexMD5(ha1, nonce, ha2)
			header = fmt.Sprintf(
				`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
				username, realm, nonce, uri, response,
			)
		case "auth":
			nc := "00000001"
			cnonce := core.RandString(32, 64)
			response := HexMD5(ha1, nonce, nc, cnonce, qop, ha2)
			header = fmt.Sprintf(
				`Digest username="%s", realm="%s", nonce="%s", uri="%s", qop=%s, nc=%s, cnonce="%s", response="%s"`,
				username, realm, nonce, uri, qop, nc, cnonce, response,
			)
		default:
			if retryBody != nil {
				_ = retryBody.Close()
			}
			return nil, errors.New("unsupported qop: " + auth)
		}

		retryReq.Header.Set("Authorization", header)

		if res, err = c.Do(retryReq); err != nil {
			return nil, err
		}
	}

	return res, nil
}

// Transport returns the shared origin-aware HTTP RoundTripper used by Do.
// Verified HTTPS and verification-skipped (origin-scoped httpx/IP) requests
// use separate connection pools so an insecure connection is never reused for
// a verified request or a cross-origin redirect.
func Transport() http.RoundTripper {
	initClients()
	return sharedTransport
}

func defaultClient() *http.Client {
	initClients()
	return client
}

func initClients() {
	clientsOnce.Do(func() {
		sharedTransport = newPolicyTransport(http.ProxyFromEnvironment)
		client = &http.Client{
			Transport:     sharedTransport,
			CheckRedirect: checkRedirect,
		}
	})
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	credOrigin, ok := req.Context().Value(credOriginKey).(string)
	if !ok || credOrigin == "" {
		credOrigin = originKey(via[0].URL)
	}
	if originKey(req.URL) != credOrigin {
		headers := make(http.Header)
		allowed := []string{"Accept", "Accept-Encoding", "Accept-Language", "Range", "If-Range", "User-Agent"}
		if req.Body != nil && req.Body != http.NoBody {
			allowed = append(allowed, "Content-Type")
		}
		if req.Context().Value(connKey) != nil {
			allowed = append(allowed, "Connection", "Upgrade", "Sec-WebSocket-Version", "Sec-WebSocket-Key", "Sec-WebSocket-Protocol")
		}
		for _, name := range allowed {
			if values := req.Header.Values(name); len(values) > 0 {
				copied := make([]string, len(values))
				copy(copied, values)
				headers[name] = copied
			}
		}
		req.Header = headers
	}
	return nil
}

func newPolicyTransport(proxyFunc func(*http.Request) (*url.URL, error)) *policyTransport {
	return newPolicyTransportWithProxyRoots(proxyFunc, nil)
}

func newPolicyTransportWithProxyRoots(
	proxyFunc func(*http.Request) (*url.URL, error),
	proxyRootCAs *x509.CertPool,
) *policyTransport {
	return &policyTransport{
		proxyFunc:             proxyFunc,
		proxyRootCAs:          proxyRootCAs,
		verified:              newTransport(false, proxyFunc, proxyRootCAs),
		insecure:              newTransport(true, proxyFunc, nil),
		insecureViaHTTPSProxy: newInsecureViaHTTPSProxyTransport(proxyFunc, proxyRootCAs),
	}
}

// newTransport relies on Go's standard http.Transport TLS handling so HTTP/2
// ALPN, SNI, TLSHandshakeTimeout, and HTTP/SOCKS proxy tunneling follow
// standard net/http semantics.
func newTransport(
	insecure bool,
	proxyFunc func(*http.Request) (*url.URL, error),
	rootCAs *x509.CertPool,
) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyFunc
	if insecure {
		transport.TLSClientConfig = insecureConfig.Clone()
	} else if rootCAs != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: rootCAs}
	}
	return transport
}

// newInsecureViaHTTPSProxyTransport isolates TLS verification between an HTTPS
// proxy and an insecure tunneled origin: Go calls DialTLSContext only for the
// first hop (the HTTPS proxy, strictly verified) and applies TLSClientConfig
// only to the inner tunneled target handshake after CONNECT.
func newInsecureViaHTTPSProxyTransport(
	proxyFunc func(*http.Request) (*url.URL, error),
	proxyRootCAs *x509.CertPool,
) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyFunc
	transport.TLSClientConfig = insecureConfig.Clone()
	dial := transport.DialContext
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialTLSWithTimeout(ctx, dial, false, proxyRootCAs, transport.TLSHandshakeTimeout, network, addr)
	}
	return transport
}

func dialTLSWithTimeout(
	ctx context.Context,
	dial func(context.Context, string, string) (net.Conn, error),
	insecure bool,
	rootCAs *x509.CertPool,
	handshakeTimeout time.Duration,
	network, addr string,
) (net.Conn, error) {
	hsCtx, cancel := mergeRequestContext(ctx, handshakeTimeout)
	defer cancel()

	conn, err := dial(hsCtx, network, addr)
	if err != nil {
		return nil, err
	}

	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		host = addr
	}

	var conf *tls.Config
	if insecure {
		conf = insecureConfig.Clone()
		if !IsIP(host) {
			conf.ServerName = host
		}
	} else {
		conf = &tls.Config{ServerName: host, RootCAs: rootCAs}
	}

	tlsConn := tls.Client(conn, conf)
	if err = tlsConn.HandshakeContext(hsCtx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// mergeRequestContext binds a dial/handshake context to both the transport's
// dial context and the original request's cancellation context (which survives
// Go's context.WithoutCancel via context.Value), plus TLSHandshakeTimeout.
func mergeRequestContext(
	dialCtx context.Context,
	handshakeTimeout time.Duration,
) (context.Context, context.CancelFunc) {
	var hsCtx context.Context
	var cancel context.CancelFunc
	if handshakeTimeout > 0 {
		hsCtx, cancel = context.WithTimeout(dialCtx, handshakeTimeout)
	} else {
		hsCtx, cancel = context.WithCancel(dialCtx)
	}

	var stopReq func() bool
	if reqCtx, ok := dialCtx.Value(reqCtxKey).(context.Context); ok && reqCtx != nil {
		stopReq = context.AfterFunc(reqCtx, cancel)
	}
	return hsCtx, func() {
		if stopReq != nil {
			stopReq()
		}
		cancel()
	}
}

type policyTransport struct {
	proxyFunc             func(*http.Request) (*url.URL, error)
	proxyRootCAs          *x509.CertPool
	verified              *http.Transport
	insecure              *http.Transport
	insecureViaHTTPSProxy *http.Transport
	handshakeTimeout      time.Duration
}

func (p *policyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.WithContext(context.WithValue(req.Context(), reqCtxKey, req.Context()))
	insecure := shouldSkipVerify(req)

	var proxyURL *url.URL
	if p.proxyFunc != nil {
		var err error
		proxyURL, err = p.proxyFunc(req)
		if err != nil {
			return nil, err
		}
	}

	if req.Context().Value(connKey) != nil {
		return p.roundTripWithConn(req, insecure, proxyURL)
	}
	if insecure {
		if proxyURL != nil && strings.EqualFold(proxyURL.Scheme, "https") {
			return p.insecureViaHTTPSProxy.RoundTrip(req)
		}
		return p.insecure.RoundTrip(req)
	}
	return p.verified.RoundTrip(req)
}

// roundTripWithConn runs a single HTTP/1.1 request on an unpooled transport so
// WithConn callers (WebSocket upgrades and Hikvision ISAPI audioData PUT) get
// exclusive ownership of the dialed connection without sending "Connection: close"
// or reusing an unrelated pooled socket.
func (p *policyTransport) roundTripWithConn(
	req *http.Request,
	insecure bool,
	proxyURL *url.URL,
) (*http.Response, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = p.proxyFunc
	if p.handshakeTimeout > 0 {
		transport.TLSHandshakeTimeout = p.handshakeTimeout
	}
	transport.ForceAttemptHTTP2 = false
	// Do NOT set DisableKeepAlives: that sends "Connection: close" on the wire,
	// causing ISAPI cameras to close the socket before audio can be written.
	// MaxIdleConnsPerHost = -1 prevents Go from keeping or peeking on the socket
	// after the response while keeping HTTP keep-alive semantics on the wire.
	transport.DisableKeepAlives = false
	transport.MaxIdleConnsPerHost = -1
	if insecure {
		transport.TLSClientConfig = insecureConfig.Clone()
	}

	var cur atomic.Pointer[hijackableConn]
	baseDial := transport.DialContext
	wrap := func(raw net.Conn) net.Conn {
		hc := &hijackableConn{Conn: raw}
		cur.Store(hc)
		if pconn, ok := req.Context().Value(connKey).(*net.Conn); ok {
			*pconn = raw
		}
		return hc
	}

	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := baseDial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return wrap(conn), nil
	}

	httpsProxy := proxyURL != nil && strings.EqualFold(proxyURL.Scheme, "https")
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// DialTLSContext runs only for the first hop: verify strictly if that hop
		// is an HTTPS proxy, otherwise apply the origin's TLS policy.
		dialInsecure := insecure && !httpsProxy
		var rootCAs *x509.CertPool
		if httpsProxy {
			rootCAs = p.proxyRootCAs
		}
		conn, err := dialTLSWithTimeout(ctx, baseDial, dialInsecure, rootCAs, transport.TLSHandshakeTimeout, network, addr)
		if err != nil {
			return nil, err
		}
		return wrap(conn), nil
	}

	// Once response headers begin arriving, defer closing the raw socket when
	// transport.readLoop exits on MaxIdleConnsPerHost = -1. Before that point,
	// errors or cancellations close the raw socket normally.
	trace := &httptrace.ClientTrace{
		GotFirstResponseByte: func() {
			if hc := cur.Load(); hc != nil {
				hc.deferClose.Store(true)
			}
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))

	stopCancel := context.AfterFunc(req.Context(), func() {
		if hc := cur.Load(); hc != nil {
			hc.forceClose()
		}
	})
	res, err := transport.RoundTrip(req)
	if err != nil {
		stopCancel()
		if hc := cur.Load(); hc != nil {
			hc.forceClose()
		}
		return nil, err
	}

	if res.StatusCode == http.StatusSwitchingProtocols {
		if _, writable := res.Body.(io.ReadWriteCloser); writable {
			// Go only hands ownership of the connection to res.Body when the
			// 101 includes valid Upgrade headers; stopCancel can be released now
			// and res.Body.Close() closes raw directly.
			stopCancel()
			if hc := cur.Load(); hc != nil {
				hc.deferClose.Store(false)
			}
			return res, nil
		}
	}
	if hc := cur.Load(); hc != nil {
		// Keep stopCancel active until Close() so cancelling req.Context() while
		// reading a stalled response body still tears down the underlying socket.
		res.Body = &ownedBody{ReadCloser: res.Body, conn: hc, stopCancel: stopCancel}
	} else {
		stopCancel()
	}
	return res, nil
}

type hijackableConn struct {
	net.Conn
	deferClose atomic.Bool
	closeOnce  sync.Once
}

func (c *hijackableConn) Close() error {
	if c.deferClose.Load() {
		return nil
	}
	return c.forceClose()
}

func (c *hijackableConn) forceClose() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.Conn.Close()
	})
	return err
}

type ownedBody struct {
	io.ReadCloser
	conn       *hijackableConn
	stopCancel func() bool
}

func (b *ownedBody) Close() error {
	if b.stopCancel != nil {
		b.stopCancel()
	}
	err := b.ReadCloser.Close()
	_ = b.conn.forceClose()
	return err
}

func shouldSkipVerify(req *http.Request) bool {
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return false
	}
	policy, ok := req.Context().Value(tlsPolicyKey).(tlsPolicy)
	return ok && policy.insecureOrigin != "" && policy.insecureOrigin == originKey(req.URL)
}

func originKey(u *url.URL) string {
	scheme := asciiLower(u.Scheme)
	if scheme == "httpx" {
		scheme = "https"
	}
	// Use ASCII-only lowercasing on the host (excluding any case-sensitive IPv6
	// zone identifier) so non-ASCII Unicode characters (e.g. 'İ') never fold to
	// a different ASCII hostname ('i') and distinct IPv6 zones stay distinct.
	host := u.Hostname()
	if ipPart, zone, hasZone := strings.Cut(host, "%"); hasZone {
		host = asciiLower(ipPart) + "%" + zone
	} else {
		host = asciiLower(host)
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

var (
	clientsOnce     sync.Once
	sharedTransport *policyTransport
	client          *http.Client
)

type key string

var (
	connKey       = key("conn")
	tlsPolicyKey  = key("tlsPolicy")
	credOriginKey = key("credOrigin")
	reqCtxKey     = key("reqCtx")
)

var insecureConfig = &tls.Config{
	InsecureSkipVerify: true,
	CipherSuites: []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,

		// this cipher suites disabled starting from https://tip.golang.org/doc/go1.22
		// but cameras can't work without them https://github.com/AlexxIT/go2rtc/issues/1172
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256, // insecure
		tls.TLS_RSA_WITH_AES_256_GCM_SHA384, // insecure

		// older Axis firmware (e.g. M5054 on 6.53.4) supports neither ECDHE
		// nor the GCM suites above, only RSA-key-exchange or DHE CBC suites
		tls.TLS_RSA_WITH_AES_128_CBC_SHA, // insecure
		tls.TLS_RSA_WITH_AES_256_CBC_SHA, // insecure
	},
}

func WithConn() (context.Context, *net.Conn) {
	pconn := new(net.Conn)
	return context.WithValue(context.Background(), connKey, pconn), pconn
}

func Close(res *http.Response) {
	if res.Body != nil {
		_ = res.Body.Close()
	}
}

func IsIP(hostname string) bool {
	return net.ParseIP(hostname) != nil
}
