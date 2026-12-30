package probe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	typeA    = 1
	typeAAAA = 28

	// Nothing listens here
	deadResolver = "127.0.0.1:1"
)

// Start a DNS server which gives the same answers for every hostname,
// a type that isn't in answers gets a SERVFAIL
func startDNS(t *testing.T, answers map[uint16][]string) string {
	t.Helper()

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		buf := make([]byte, 1500)
		for {
			n, client, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			query := buf[:n]

			// Question is hostname, type and class, after a header of 12 bytes
			end := 12 + bytes.IndexByte(query[12:], 0) + 5
			queryType := binary.BigEndian.Uint16(query[end-4:])

			addrs, exists := answers[queryType]
			flags := byte(0x80)
			if !exists {
				flags |= 2
			}

			reply := []byte{query[0], query[1], 0x81, flags, 0, 1, 0, byte(len(addrs)), 0, 0, 0, 0}
			reply = append(reply, query[12:end]...)
			for _, addr := range addrs {
				ip := netip.MustParseAddr(addr).AsSlice()
				reply = append(reply, 0xc0, 12)
				reply = binary.BigEndian.AppendUint16(reply, queryType)
				reply = append(reply, 0, 1, 0, 0, 0, 60, 0, byte(len(ip)))
				reply = append(reply, ip...)
			}
			_, _ = conn.WriteTo(reply, client)
		}
	}()

	return conn.LocalAddr().String()
}

// Use a DNS server in place of the resolver of this computer
func setDefaultResolver(t *testing.T, server string) {
	defaultResolver := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = defaultResolver })

	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", server)
		},
	}
}

// Start web servers on 127.0.0.1 and [::1] with the same port, and
// return the port and a function which returns the requests since its last call
func startHTTP(t *testing.T) (string, func() []string) {
	t.Helper()

	var mu sync.Mutex
	requests := []string{}

	start := func(addr string) string {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("can't listen on %s: %s", addr, err)
		}
		server := httptest.NewUnstartedServer(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				family := "ipv6"
				if listener.Addr().(*net.TCPAddr).IP.To4() != nil {
					family = "ipv4"
				}
				requests = append(requests, family+" "+r.Host)
			}),
		)
		_ = server.Listener.Close()
		server.Listener = listener
		server.Start()
		t.Cleanup(server.Close)

		_, port, _ := net.SplitHostPort(listener.Addr().String())
		return port
	}

	port := start("127.0.0.1:0")
	start("[::1]:" + port)

	return port, func() []string {
		mu.Lock()
		defer mu.Unlock()
		defer func() { requests = []string{} }()
		return requests
	}
}

func probe(target string, config Config, dnsCache *sync.Map) error {
	config.HTTP.Method = "HEAD"
	if config.Timeout == 0 {
		config.Timeout = 5 * time.Second
	}
	return ProbeHTTP(
		context.Background(),
		target,
		config,
		dnsCache,
		slog.New(slog.DiscardHandler),
	)
}

func TestProbeHTTPAddress(t *testing.T) {
	setDefaultResolver(t, startDNS(t, map[uint16][]string{typeA: {}, typeAAAA: {}}))
	port, requests := startHTTP(t)

	tests := []struct {
		host   string
		family Family
		want   string
		err    error
	}{
		{"127.0.0.1", "", "ipv4", nil},
		{"127.0.0.1", FamilyIPv4, "ipv4", nil},
		{"127.0.0.1", FamilyIPv6, "", ErrNoAddress},
		{"[::1]", "", "ipv6", nil},
		{"[::1]", FamilyIPv4, "", ErrNoAddress},
		{"[::1]", FamilyIPv6, "ipv6", nil},
	}
	for _, test := range tests {
		for _, scheme := range []string{"", "http://"} {
			host := test.host + ":" + port
			err := probe(scheme+host, Config{Family: test.family}, &sync.Map{})
			if !errors.Is(err, test.err) {
				t.Errorf("%s%s with family %q: got error %v, want %v", scheme, host, test.family, err, test.err)
			}

			got := requests()
			if test.want == "" && len(got) != 0 {
				t.Errorf("%s%s with family %q: got requests %q, want none", scheme, host, test.family, got)
			}
			if test.want != "" && (len(got) != 1 || got[0] != test.want+" "+host) {
				t.Errorf("%s%s with family %q: got requests %q, want one", scheme, host, test.family, got)
			}
		}
	}
}

// Connections, and lookups with a configured resolver, only leave through the interface
func TestProbeHTTPBindInterface(t *testing.T) {
	server := startDNS(t, map[uint16][]string{typeA: {"127.0.0.1"}, typeAAAA: {"::1"}})
	setDefaultResolver(t, server)
	port, requests := startHTTP(t)

	tests := []struct {
		name          string
		host          string
		bindInterface string
		config        Config
		err           error
	}{
		{"connection", "127.0.0.1", "lo", Config{}, nil},
		{"connection", "127.0.0.1", "missing", Config{}, syscall.ENODEV},
		{"host resolver", "target.test", "lo", Config{HostResolver: server}, nil},
		{"host resolver", "target.test", "missing", Config{HostResolver: server}, ErrDNSResolutionImpossible},
		{
			"fallback resolver", "target.test", "lo",
			Config{HostResolver: deadResolver, FallbackResolvers: []string{server}}, nil,
		},
		{
			"fallback resolver", "target.test", "missing",
			Config{HostResolver: deadResolver, FallbackResolvers: []string{server}}, ErrDNSResolutionImpossible,
		},
	}
	for _, test := range tests {
		test.config.BindInterface = test.bindInterface
		err := probe(test.host+":"+port, test.config, &sync.Map{})
		if !errors.Is(err, test.err) {
			t.Errorf("%s through %s: got error %v, want %v", test.name, test.bindInterface, err, test.err)
		}
		if got := requests(); (len(got) == 1) != (test.err == nil) {
			t.Errorf("%s through %s: got requests %q", test.name, test.bindInterface, got)
		}
	}
}

func TestProbeHTTPNoHost(t *testing.T) {
	setDefaultResolver(t, startDNS(t, map[uint16][]string{typeA: {}, typeAAAA: {}}))

	for _, target := range []string{"", "http://", "http://:80"} {
		if err := probe(target, Config{}, &sync.Map{}); !errors.Is(err, ErrDNSNXDomain) {
			t.Errorf("%q: got error %v, want %v", target, err, ErrDNSNXDomain)
		}
	}
}

func TestProbeHTTPAddressTimeout(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		// Connections are never accepted, so there is no response
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("can't listen on %s: %s", addr, err)
		}
		t.Cleanup(func() { _ = listener.Close() })

		err = probe(
			"http://"+listener.Addr().String(),
			Config{Timeout: 100 * time.Millisecond},
			&sync.Map{},
		)
		if !errors.Is(err, ErrProbeTimeout) {
			t.Errorf("%s: got error %v, want %v", addr, err, ErrProbeTimeout)
		}
	}
}

func TestProbeHTTPFamily(t *testing.T) {
	port, requests := startHTTP(t)

	v4, v6 := []string{"127.0.0.1"}, []string{"::1"}

	tests := []struct {
		name    string
		answers map[uint16][]string
		family  Family
		want    string
		err     error
	}{
		{"both", map[uint16][]string{typeA: v4, typeAAAA: v6}, FamilyIPv4, "ipv4", nil},
		{"both", map[uint16][]string{typeA: v4, typeAAAA: v6}, FamilyIPv6, "ipv6", nil},
		{"only IPv4", map[uint16][]string{typeA: v4, typeAAAA: {}}, "", "ipv4", nil},
		{"only IPv4", map[uint16][]string{typeA: v4, typeAAAA: {}}, FamilyIPv4, "ipv4", nil},
		{"only IPv4", map[uint16][]string{typeA: v4, typeAAAA: {}}, FamilyIPv6, "", ErrNoAddress},
		{"only IPv6", map[uint16][]string{typeA: {}, typeAAAA: v6}, FamilyIPv4, "", ErrNoAddress},
		{"only IPv6", map[uint16][]string{typeA: {}, typeAAAA: v6}, FamilyIPv6, "ipv6", nil},
		{"none", map[uint16][]string{typeA: {}, typeAAAA: {}}, "", "", ErrDNSNXDomain},
		{"none", map[uint16][]string{typeA: {}, typeAAAA: {}}, FamilyIPv6, "", ErrNoAddress},
	}
	for _, test := range tests {
		server := startDNS(t, test.answers)
		setDefaultResolver(t, server)

		for resolver, config := range map[string]Config{
			"host":     {Family: test.family},
			"fallback": {Family: test.family, HostResolver: deadResolver, FallbackResolvers: []string{server}},
		} {
			err := probe("http://target.test:"+port, config, &sync.Map{})
			if !errors.Is(err, test.err) {
				t.Errorf(
					"%s with family %q and %s resolver: got error %v, want %v",
					test.name, test.family, resolver, err, test.err,
				)
			}

			got := requests()
			if test.want == "" && len(got) != 0 {
				t.Errorf(
					"%s with family %q and %s resolver: got requests %q, want none",
					test.name, test.family, resolver, got,
				)
			}
			if test.want != "" && (len(got) != 1 || got[0] != test.want+" target.test.:"+port) {
				t.Errorf(
					"%s with family %q and %s resolver: got requests %q, want one with %s",
					test.name, test.family, resolver, got, test.want,
				)
			}
		}
	}
}

func TestProbeHTTPFamilyLookupFails(t *testing.T) {
	port, requests := startHTTP(t)

	// Lookup of IPv6 addresses fails, which doesn't mean that there are none
	setDefaultResolver(t, startDNS(t, map[uint16][]string{typeA: {"127.0.0.1"}}))
	fallback := startDNS(t, map[uint16][]string{typeA: {"127.0.0.1"}, typeAAAA: {"::1"}})

	config := Config{Family: FamilyIPv6}
	if err := probe("target.test:"+port, config, &sync.Map{}); !errors.Is(err, ErrDNSResolutionImpossible) {
		t.Errorf("without fallback resolver: got error %v, want %v", err, ErrDNSResolutionImpossible)
	}

	config.FallbackResolvers = []string{fallback}
	if err := probe("target.test:"+port, config, &sync.Map{}); err != nil {
		t.Errorf("with fallback resolver: got error %v", err)
	}
	if got := requests(); len(got) != 1 || got[0] != "ipv6 target.test.:"+port {
		t.Errorf("got requests %q, want one with ipv6", got)
	}
}

func TestProbeHTTPFamilyCache(t *testing.T) {
	port, requests := startHTTP(t)

	target := "http://target.test:" + port
	dnsCache := &sync.Map{}
	setDefaultResolver(t, deadResolver)

	// The first lookup only finds IPv6 addresses, which are no use for the others
	fallback := startDNS(t, map[uint16][]string{typeA: {"127.0.0.1"}, typeAAAA: {"::1"}})
	for _, family := range []Family{FamilyIPv6, "", FamilyIPv4} {
		config := Config{Family: family, HostResolver: deadResolver, FallbackResolvers: []string{fallback}}
		if err := probe(target, config, dnsCache); err != nil {
			t.Fatalf("family %q: got error %v", family, err)
		}
	}
	requests()

	// With all resolvers dead, addresses of the right family come from the cache
	for family, want := range map[Family]string{"": "ipv4", FamilyIPv4: "ipv4", FamilyIPv6: "ipv6"} {
		config := Config{Family: family, HostResolver: deadResolver, FallbackResolvers: []string{deadResolver}}
		if err := probe(target, config, dnsCache); err != nil {
			t.Errorf("family %q from cache: got error %v", family, err)
		}
		if got := requests(); len(got) != 1 || got[0] != want+" target.test.:"+port {
			t.Errorf("family %q from cache: got requests %q, want one with %s", family, got, want)
		}
	}

	// Addresses of another target are of no use
	config := Config{HostResolver: deadResolver, FallbackResolvers: []string{deadResolver}}
	if err := probe("http://other.test:"+port, config, dnsCache); !errors.Is(err, ErrDNSResolutionImpossible) {
		t.Errorf("other target: got error %v, want %v", err, ErrDNSResolutionImpossible)
	}
}
