package recorder

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"syscall"
	"time"
)

// sourceNetwork restricts Streamlink HTTP requests, including redirects and nested playlists.
type sourceNetwork struct {
	allow netip.AddrPort // Exact integration fixture endpoint, zero in production
}

// Limit IPv6 to allocated global unicast space before excluding special assignments.
var globalIPv6 = netip.MustParsePrefix("2000::/3")

// Special-purpose ranges that IsGlobalUnicast and IsPrivate do not exclude.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

// publicIP rejects local and special destinations, including mapped IPv4 and translation prefixes.
func publicIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range reserved {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

var errBlocked = errors.New("non-public stream destination")

// checkAddress checks the numeric destination of each socket after DNS resolution, before connect.
func (n sourceNetwork) checkAddress(_, address string, _ syscall.RawConn) error {
	dst, err := netip.ParseAddrPort(address)
	if err != nil || (dst != n.allow && !publicIP(dst.Addr())) {
		return errBlocked
	}
	return nil
}

// proxyError hides transport details and distinguishes blocked destinations from upstream failures.
func proxyError(w http.ResponseWriter, _ *http.Request, err error) {
	if errors.Is(err, errBlocked) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	http.Error(w, "Bad Gateway", http.StatusBadGateway)
}

// proxy starts a loopback proxy for one recording. Closing it also interrupts hijacked tunnels.
func (n sourceNetwork) proxy() (string, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	dialer := net.Dialer{Timeout: 15 * time.Second, Control: n.checkAddress}
	transport := &http.Transport{
		DialContext:        dialer.DialContext,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: true,
	}
	// The standard proxy and HTTP server may print untrusted request details.
	discard := log.New(io.Discard, "", 0)
	forward := httputil.ReverseProxy{
		Transport: transport, ErrorHandler: proxyError, ErrorLog: discard,
		// Forward only the absolute HTTP target, without client proxy credentials or forwarding headers.
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.Host = p.Out.URL.Host
			// Preserve the original query bytes of signed media URLs.
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Header.Del("Proxy-Authorization")
		},
	}
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second,
		ErrorLog: discard,
		// Cancel in-flight dials and transfers together when the recording finishes.
		BaseContext: func(net.Listener) context.Context { return ctx },
		// HTTPS remains end-to-end encrypted through CONNECT.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodConnect:
				tunnel(w, r, &dialer)
			case r.URL.Scheme == "http" && r.URL.Host != "" && r.URL.User == nil:
				forward.ServeHTTP(w, r)
			default:
				http.Error(w, "Bad Request", http.StatusBadRequest)
			}
		}),
	}
	go server.Serve(listener)
	// Release the listener, idle upstream connections and any active requests.
	closeProxy := func() {
		cancel()
		server.Close()
		transport.CloseIdleConnections()
	}
	return "http://" + listener.Addr().String(), closeProxy, nil
}

// tunnel relays a single TLS session until either peer disconnects or the proxy shuts down.
func tunnel(w http.ResponseWriter, r *http.Request, dialer *net.Dialer) {
	upstream, err := dialer.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		proxyError(w, r, err)
		return
	}
	defer upstream.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	// Hijacked connections are no longer tracked by http.Server.Close.
	stop := context.AfterFunc(r.Context(), func() {
		client.Close()
		upstream.Close()
	})
	defer stop()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// Drain any bytes already buffered by the HTTP parser before reading the socket.
	go func() {
		io.Copy(upstream, buffered.Reader)
		upstream.Close()
	}()
	io.Copy(client, upstream)
}
