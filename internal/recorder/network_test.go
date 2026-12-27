package recorder

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestSourceDestinations verifies the socket policy for both address families.
func TestSourceDestinations(t *testing.T) {
	n := sourceNetwork{}
	for _, raw := range []string{
		"0.0.0.0", "0.1.2.3", "10.1.2.3", "127.1.2.3", "169.254.169.254", "172.20.1.2", "192.168.0.1",
		"100.64.1.1", "198.18.1.1", "224.1.1.1", "240.1.1.1", "255.255.255.255", "192.0.2.1",
		"::", "::1", "::ffff:127.0.0.1", "fc00::1", "fe80::1", "ff02::1", "64:ff9b::a00:1", "2001:db8::1", "2002::1",
	} {
		addr := net.JoinHostPort(raw, "443")
		if n.checkAddress("tcp", addr, nil) == nil || n.validURL("https://"+addr+"/stream") {
			t.Errorf("allowed %s", raw)
		}
	}
	for _, addr := range []string{"1.1.1.1:443", "[2606:4700:4700::1111]:80"} {
		if err := n.checkAddress("tcp", addr, nil); err != nil {
			t.Error(addr, err)
		}
	}
}

// TestSourceProxy permits only the fixture and checks redirects, CONNECT and tunnel shutdown.
func TestSourceProxy(t *testing.T) {
	// No request, including a redirected one, should ever reach the second listener.
	blocked := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("reached forbidden server")
	}))
	defer blocked.Close()
	// Use a real redirect so the client must issue a new request via the proxy.
	allowed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, blocked.URL, http.StatusFound)
	}))
	defer allowed.Close()
	n := sourceNetwork{allow: netip.MustParseAddrPort(allowed.Listener.Addr().String())}
	address, closeProxy, err := n.proxy()
	if err != nil {
		t.Fatal(err)
	}
	defer closeProxy()
	proxy, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	client := allowed.Client()
	client.Timeout = 3 * time.Second
	client.Transport.(*http.Transport).Proxy = http.ProxyURL(proxy)
	for _, target := range []string{allowed.URL, blocked.URL, "http://localhost:" + proxy.Port()} {
		res, err := client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 403 || res.Request.URL.String() == allowed.URL {
			t.Fatal(target, res.Status)
		}
	}
	if _, err := client.Get(strings.Replace(blocked.URL, "http:", "https:", 1)); err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatal("CONNECT should fail before dialing", err)
	}
	// Keep an idle CONNECT open while shutting down the proxy.
	conn, err := net.DialTimeout("tcp", proxy.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	host := allowed.Listener.Addr().String()
	io.WriteString(conn, "CONNECT "+host+" HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	header := make([]byte, len("HTTP/1.1 200 Connection Established\r\n\r\n"))
	if _, err = io.ReadFull(conn, header); err != nil || !strings.Contains(string(header), "200") {
		t.Fatal(string(header), err)
	}
	closeProxy()
	if _, err = conn.Read(header); err != io.EOF {
		t.Fatalf("idle tunnel still open: %v", err)
	}
}
