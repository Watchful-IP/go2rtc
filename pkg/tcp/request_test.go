package tcp

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func localhostURL(t *testing.T, serverURL, scheme, path string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	return scheme + "://localhost:" + port + path
}

func startConnectProxy(t *testing.T, useTLS bool) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		targetConn, err := net.DialTimeout("tcp", r.Host, 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			targetConn.Close()
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		clientConn, buf, err := hj.Hijack()
		if err != nil {
			targetConn.Close()
			return
		}
		_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() {
			defer targetConn.Close()
			defer clientConn.Close()
			_, _ = io.Copy(targetConn, buf)
		}()
		go func() {
			defer targetConn.Close()
			defer clientConn.Close()
			_, _ = io.Copy(clientConn, targetConn)
		}()
	})
	var srv *httptest.Server
	var pool *x509.CertPool
	if useTLS {
		srv = httptest.NewTLSServer(handler)
		pool = x509.NewCertPool()
		pool.AddCert(srv.Certificate())
	} else {
		srv = httptest.NewServer(handler)
	}
	t.Cleanup(srv.Close)
	return srv, pool
}

func TestDoTLSIsolationAndSNI(t *testing.T) {
	var seenSNI string
	var mu sync.Mutex
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.TLS != nil {
			seenSNI = r.TLS.ServerName
		}
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	// 1. httpx:// to a non-IP hostname succeeds, sends SNI, and leaves an idle
	//    connection in the insecure transport pool.
	req, err := http.NewRequest("GET", localhostURL(t, srv.URL, "httpx", "/one"), nil)
	require.NoError(t, err)
	res, err := Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	require.Equal(t, "ok", string(body))

	mu.Lock()
	require.Equal(t, "localhost", seenSNI)
	mu.Unlock()

	// 2. Plain https:// to the exact same host:port MUST NOT reuse the insecure
	//    pooled connection; it must verify the certificate and fail.
	req2, err := http.NewRequest("GET", localhostURL(t, srv.URL, "https", "/two"), nil)
	require.NoError(t, err)
	res2, err := Do(req2)
	if res2 != nil {
		res2.Body.Close()
	}
	require.Error(t, err)
}

func TestDoHttpxRedirectSameOriginVsCrossOrigin(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "other")
	}))
	defer other.Close()

	var primary *httptest.Server
	primary = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/target":
			_, _ = io.WriteString(w, "same-ok")
		case "/cross":
			http.Redirect(w, r, localhostURL(t, other.URL, "https", "/"), http.StatusFound)
		case "/cross-ip":
			// Redirect to a different self-signed IP:port origin must NOT inherit skip-verify.
			http.Redirect(w, r, other.URL+"/", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer primary.Close()

	// Same-origin redirect keeps the authorized httpx policy.
	req, err := http.NewRequest("GET", localhostURL(t, primary.URL, "httpx", "/same"), nil)
	require.NoError(t, err)
	res, err := Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	require.Equal(t, "same-ok", string(body))

	// Cross-origin hostname redirect must NOT inherit skip-verify.
	reqCross, err := http.NewRequest("GET", localhostURL(t, primary.URL, "httpx", "/cross"), nil)
	require.NoError(t, err)
	resCross, err := Do(reqCross)
	if resCross != nil {
		resCross.Body.Close()
	}
	require.Error(t, err)

	// Cross-origin IP redirect must NOT bypass certificate verification either.
	reqCrossIP, err := http.NewRequest("GET", localhostURL(t, primary.URL, "httpx", "/cross-ip"), nil)
	require.NoError(t, err)
	resCrossIP, err := Do(reqCrossIP)
	if resCrossIP != nil {
		resCrossIP.Body.Close()
	}
	require.Error(t, err)
}

func TestDerivedRequestPreservesStrictTLSPolicyForIP(t *testing.T) {
	ipTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "secret")
	}))
	defer ipTarget.Close()

	// Simulate an initial verified https:// request whose context already has
	// strict tlsPolicy{insecureOrigin: ""}, then a derived request (like mp4's
	// rangeSniff / fileHTTP.fetch) calling Do with res.Request.Clone(ctx) pointed
	// at a redirected https://127.0.0.1:port URL.
	strictCtx := context.WithValue(context.Background(), tlsPolicyKey, tlsPolicy{})
	req, err := http.NewRequestWithContext(strictCtx, "GET", ipTarget.URL+"/range", nil)
	require.NoError(t, err)
	res, err := Do(req)
	if res != nil {
		res.Body.Close()
	}
	require.Error(t, err, "derived request from a verified flow must not gain an IP skip-verify exception")
}

func TestProxyTLSIsolationHTTPAndHTTPS(t *testing.T) {
	camera := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "camera-ok")
	}))
	defer camera.Close()

	httpProxy, _ := startConnectProxy(t, false)
	httpProxyURL, err := url.Parse(httpProxy.URL)
	require.NoError(t, err)

	httpsProxy, httpsProxyPool := startConnectProxy(t, true)
	httpsProxyURL, err := url.Parse(httpsProxy.URL)
	require.NoError(t, err)

	doWithTransport := func(tr *policyTransport, rawURL string, withConn bool) (*http.Response, error) {
		ctx := context.Background()
		var pconn *net.Conn
		if withConn {
			ctx, pconn = WithConn()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
		require.NoError(t, err)
		if req.URL.Scheme == "httpx" {
			req.URL.Scheme = "https"
			req = req.WithContext(context.WithValue(req.Context(), tlsPolicyKey, tlsPolicy{insecureOrigin: originKey(req.URL)}))
		} else {
			req = req.WithContext(context.WithValue(req.Context(), tlsPolicyKey, tlsPolicy{}))
		}
		res, err := (&http.Client{Transport: tr}).Do(req)
		if err == nil && withConn {
			require.NotNil(t, *pconn)
		}
		return res, err
	}

	// 1. HTTP CONNECT proxy: httpx:// target succeeds on both normal and WithConn;
	//    strict https:// target fails certificate verification.
	trHTTP := newPolicyTransport(http.ProxyURL(httpProxyURL))
	for _, withConn := range []bool{false, true} {
		res, err := doWithTransport(trHTTP, localhostURL(t, camera.URL, "httpx", "/"), withConn)
		require.NoError(t, err, "http proxy + httpx withConn=%v", withConn)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		require.NoError(t, err)
		require.Equal(t, "camera-ok", string(body))

		resStrict, err := doWithTransport(trHTTP, localhostURL(t, camera.URL, "https", "/"), withConn)
		if resStrict != nil {
			resStrict.Body.Close()
		}
		require.Error(t, err, "http proxy + strict https must verify camera withConn=%v", withConn)
	}

	// 2. Untrusted HTTPS proxy: MUST FAIL even for httpx:// target (proxy cert
	//    verification is never bypassed by an insecure origin policy).
	trUntrustedHTTPS := newPolicyTransport(http.ProxyURL(httpsProxyURL))
	for _, withConn := range []bool{false, true} {
		res, err := doWithTransport(trUntrustedHTTPS, localhostURL(t, camera.URL, "httpx", "/"), withConn)
		if res != nil {
			res.Body.Close()
		}
		require.Error(t, err, "untrusted https proxy must fail even for httpx withConn=%v", withConn)
	}

	// 3. Trusted HTTPS proxy: verifies proxy with proxyRootCAs, skips verification
	//    ONLY on the inner tunneled httpx:// camera (still rejects strict https:// camera).
	trTrustedHTTPS := newPolicyTransportWithProxyRoots(http.ProxyURL(httpsProxyURL), httpsProxyPool)
	for _, withConn := range []bool{false, true} {
		res, err := doWithTransport(trTrustedHTTPS, localhostURL(t, camera.URL, "httpx", "/"), withConn)
		require.NoError(t, err, "trusted https proxy + httpx withConn=%v", withConn)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		require.NoError(t, err)
		require.Equal(t, "camera-ok", string(body))

		resStrict, err := doWithTransport(trTrustedHTTPS, localhostURL(t, camera.URL, "https", "/"), withConn)
		if resStrict != nil {
			resStrict.Body.Close()
		}
		require.Error(t, err, "trusted https proxy + strict https must verify camera withConn=%v", withConn)
	}
}

func TestDoRedirectAndDigestOriginIsolation(t *testing.T) {
	var otherAuth, otherCustom string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherAuth = r.Header.Get("Authorization")
		otherCustom = r.Header.Get("X-Api-Key")
		_, _ = io.WriteString(w, "other")
	}))
	defer other.Close()

	// Cross-origin redirect on Digest retry MUST strip Authorization, and
	// initial cross-origin redirect MUST strip custom headers.
	var primary *httptest.Server
	primary = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir-custom":
			http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
		case "/digest-then-redir":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Digest ") {
				w.Header().Set("WWW-Authenticate", `Digest realm="cam", nonce="abc", qop="auth"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, other.URL+"/after-digest", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer primary.Close()

	// 1. Custom header stripped on cross-origin redirect.
	req, err := http.NewRequest("GET", primary.URL+"/redir-custom", nil)
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", "top-secret")
	res, err := Do(req)
	require.NoError(t, err)
	res.Body.Close()
	require.Empty(t, otherCustom, "cross-origin redirect must strip custom headers")

	// 2. Digest retry followed by cross-origin redirect strips Authorization.
	u, err := url.Parse(primary.URL + "/digest-then-redir")
	require.NoError(t, err)
	u.User = url.UserPassword("admin", "secret")
	req2, err := http.NewRequest("GET", u.String(), nil)
	require.NoError(t, err)
	res2, err := Do(req2)
	require.NoError(t, err)
	res2.Body.Close()
	require.Empty(t, otherAuth, "cross-origin redirect after Digest retry must strip Authorization")
}

func TestDoDigestRetryDoesNotReattachBodyAfterPostToGetRedirect(t *testing.T) {
	var seenMethod, seenBody string
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/submit":
			http.Redirect(w, r, "/target", http.StatusSeeOther)
		case "/target":
			attempts++
			b, _ := io.ReadAll(r.Body)
			if attempts == 1 {
				w.Header().Set("WWW-Authenticate", `Digest realm="cam", nonce="n1", qop="auth"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			seenMethod = r.Method
			seenBody = string(b)
			_, _ = io.WriteString(w, "done")
		case "/unreplayable":
			attempts++
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("WWW-Authenticate", `Digest realm="cam", nonce="n2", qop="auth"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	// POST -> 303 GET -> 401 Digest must NOT regain the POST body on retry.
	u, err := url.Parse(srv.URL + "/submit")
	require.NoError(t, err)
	u.User = url.UserPassword("admin", "pass")
	req, err := http.NewRequest("POST", u.String(), strings.NewReader("payload"))
	require.NoError(t, err)
	res, err := Do(req)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "GET", seenMethod)
	require.Empty(t, seenBody)

	// Non-replayable body (GetBody == nil) must skip Digest retry and return 401 cleanly.
	attempts = 0
	u2, err := url.Parse(srv.URL + "/unreplayable")
	require.NoError(t, err)
	u2.User = url.UserPassword("admin", "pass")
	req2, err := http.NewRequest("POST", u2.String(), io.NopCloser(strings.NewReader("stream")))
	require.NoError(t, err)
	req2.GetBody = nil
	res2, err := Do(req2)
	require.NoError(t, err)
	res2.Body.Close()
	require.Equal(t, http.StatusUnauthorized, res2.StatusCode)
	require.Equal(t, 1, attempts)
}

func TestWithConnISAPIWriteAfterZeroLength200(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	type serverResult struct {
		connHeader string
		audio      string
		eof        bool
		err        error
	}
	done := make(chan serverResult, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- serverResult{err: err}
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			done <- serverResult{err: err}
			return
		}
		connHdr := req.Header.Get("Connection")
		// Zero-length 200 OK like Hikvision ISAPI /audioData.
		_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
		if err != nil {
			done <- serverResult{err: err}
			return
		}
		// Read the raw audio payload the client writes directly to *pconn.
		audio := make([]byte, 10)
		_, err = io.ReadFull(br, audio)
		if err != nil {
			done <- serverResult{connHeader: connHdr, err: err}
			return
		}
		// After client closes response/conn, server should observe clean EOF.
		extra := make([]byte, 1)
		_, eofErr := br.Read(extra)
		done <- serverResult{connHeader: connHdr, audio: string(audio), eof: eofErr != nil}
	}()

	ctx, pconn := WithConn()
	req, err := http.NewRequestWithContext(ctx, "PUT", "http://"+ln.Addr().String()+"/ISAPI/System/TwoWayAudio/channels/1/audioData", nil)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", "0")

	res, err := Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NotNil(t, *pconn)

	// Give transport's readLoop a moment to finish exiting so we prove it did not close the socket.
	time.Sleep(25 * time.Millisecond)

	_, err = (*pconn).Write([]byte("AUDIOBYTES"))
	require.NoError(t, err, "ISAPI must be able to write raw audio after zero-length 200")
	Close(res)

	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.NotEqual(t, "close", strings.ToLower(r.connHeader), "must not send Connection: close")
		require.Equal(t, "AUDIOBYTES", r.audio)
		require.True(t, r.eof)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ISAPI mock server")
	}
}

func TestDoTLSHandshakeTimeoutAndCancelClosePeer(t *testing.T) {
	assertPeerClosed := func(t *testing.T, accepted <-chan net.Conn) {
		t.Helper()
		select {
		case conn := <-accepted:
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			buf := make([]byte, 256)
			for {
				_, rerr := conn.Read(buf)
				if rerr != nil {
					var netErr net.Error
					if errors.As(rerr, &netErr) && netErr.Timeout() {
						t.Fatalf("peer connection stayed open until read deadline: %v", rerr)
					}
					return
				}
			}
		case <-time.After(time.Second):
			t.Fatal("server never accepted connection")
		}
	}

	startStalledListener := func(t *testing.T) (net.Listener, <-chan net.Conn) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := ln.Accept()
			if err == nil {
				accepted <- conn
			}
		}()
		return ln, accepted
	}

	t.Run("transport TLSHandshakeTimeout", func(t *testing.T) {
		ln, accepted := startStalledListener(t)
		tr := newPolicyTransport(nil)
		tr.handshakeTimeout = 150 * time.Millisecond
		c := &http.Client{Transport: tr}

		ctx, _ := WithConn()
		ctx = context.WithValue(ctx, tlsPolicyKey, tlsPolicy{insecureOrigin: "https://" + ln.Addr().String()})
		req, err := http.NewRequestWithContext(ctx, "GET", "https://"+ln.Addr().String()+"/", nil)
		require.NoError(t, err)

		errCh := make(chan error, 1)
		go func() {
			res, err := c.Do(req)
			if res != nil {
				res.Body.Close()
			}
			errCh <- err
		}()

		select {
		case err := <-errCh:
			require.Error(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("c.Do did not respect TLSHandshakeTimeout within 2s")
		}
		assertPeerClosed(t, accepted)
	})

	t.Run("request context cancellation", func(t *testing.T) {
		ln, accepted := startStalledListener(t)
		tr := newPolicyTransport(nil)
		tr.handshakeTimeout = 10 * time.Second
		c := &http.Client{Transport: tr}

		baseCtx, _ := WithConn()
		ctx, cancel := context.WithTimeout(baseCtx, 150*time.Millisecond)
		defer cancel()
		ctx = context.WithValue(ctx, tlsPolicyKey, tlsPolicy{insecureOrigin: "https://" + ln.Addr().String()})
		req, err := http.NewRequestWithContext(ctx, "GET", "https://"+ln.Addr().String()+"/", nil)
		require.NoError(t, err)

		errCh := make(chan error, 1)
		go func() {
			res, err := c.Do(req)
			if res != nil {
				res.Body.Close()
			}
			errCh <- err
		}()

		select {
		case err := <-errCh:
			require.Error(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("c.Do did not respect request cancellation within 2s")
		}
		assertPeerClosed(t, accepted)
	})
}

func TestWithConnPopulatedEvenAfterPooledRequest(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	// Warm the pooled insecure transport first.
	warmReq, err := http.NewRequest("GET", srv.URL+"/warm", nil)
	require.NoError(t, err)
	warmRes, err := Do(warmReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, warmRes.Body)
	warmRes.Body.Close()

	// A subsequent WithConn request to the exact same origin must still dial and set pconn.
	ctx, pconn := WithConn()
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/raw", nil)
	require.NoError(t, err)
	res, err := Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	require.NotNil(t, *pconn)
}

func TestDoConcurrentSafe(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			scheme := "httpx"
			if i%2 == 1 {
				scheme = "https"
			}
			req, err := http.NewRequest("GET", localhostURL(t, srv.URL, scheme, "/"), nil)
			require.NoError(t, err)
			res, err := Do(req)
			if scheme == "httpx" {
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
			} else {
				if res != nil {
					res.Body.Close()
				}
				require.Error(t, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestOriginKeyNormalization(t *testing.T) {
	u1, _ := url.Parse("https://Example.COM/a")
	u2, _ := url.Parse("https://example.com:443/b")
	u3, _ := url.Parse("https://example.com:8443/b")
	u4, _ := url.Parse("http://example.com:8443/b")
	u5, _ := url.Parse("httpx://Example.COM/c")
	u6, _ := url.Parse("https://İ.example/d")
	u7, _ := url.Parse("https://i.example/d")
	u8, _ := url.Parse("https://[fe80::1%25Eth0]:8443/e")
	u9, _ := url.Parse("https://[fe80::1%25eth0]:8443/e")
	require.Equal(t, originKey(u1), originKey(u2))
	require.Equal(t, originKey(u1), originKey(u5))
	require.NotEqual(t, originKey(u1), originKey(u3))
	require.NotEqual(t, originKey(u3), originKey(u4), "originKey must distinguish scheme on same host:port")
	require.NotEqual(t, originKey(u6), originKey(u7), "originKey must not fold Unicode İ onto ASCII i")
	require.NotEqual(t, originKey(u8), originKey(u9), "originKey must preserve case-sensitive IPv6 zone names")
	require.Equal(t, "https://example.com:443", originKey(u1))
	require.Equal(t, "http://example.com:8443", originKey(u4))
	require.True(t, insecureConfig.Clone().InsecureSkipVerify)
	var _ *tls.Config = insecureConfig
	_ = fmt.Sprint(u4)
}

func TestWithConnCancelMidBodyUnblocksRead(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		_, _ = http.ReadRequest(br)
		// Send headers promising 100 bytes, then stall mid-body.
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhello")
		time.Sleep(5 * time.Second)
	}()

	baseCtx, _ := WithConn()
	ctx, cancel := context.WithCancel(baseCtx)
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+ln.Addr().String()+"/stall", nil)
	require.NoError(t, err)

	res, err := Do(req)
	require.NoError(t, err)
	defer Close(res)

	readErr := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(res.Body)
		readErr <- err
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-readErr:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("body read remained blocked after cancelling WithConn request context")
	}
}

func TestWithConnCrossOriginRedirectPreservesWebSocketHeaders(t *testing.T) {
	var seenUpgrade, seenKey, seenCustom string
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUpgrade = r.Header.Get("Upgrade")
		seenKey = r.Header.Get("Sec-WebSocket-Key")
		seenCustom = r.Header.Get("X-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/ws", http.StatusFound)
	}))
	defer src.Close()

	ctx, _ := WithConn()
	req, err := http.NewRequestWithContext(ctx, "GET", src.URL+"/start", nil)
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("X-Secret", "drop-me")

	res, err := Do(req)
	require.NoError(t, err)
	Close(res)
	require.Equal(t, "websocket", seenUpgrade)
	require.Equal(t, "dGhlIHNhbXBsZSBub25jZQ==", seenKey)
	require.Empty(t, seenCustom)
}
