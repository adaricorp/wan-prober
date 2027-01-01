package probe

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"

	"github.com/prometheus/common/version"
)

var (
	userAgent = fmt.Sprintf("Adari WAN prober/%s", version.Version)
)

type dnsCacheKey struct {
	target string
	family Family
}

// Look up the addresses of a host which are of the address family
func lookupHost(
	ctx context.Context,
	resolver *net.Resolver,
	host string,
	family Family,
) ([]net.IPAddr, error) {
	if family == "" {
		return resolver.LookupIPAddr(ctx, host)
	}

	// Only ask for addresses of the address family, when asking for both
	// we wouldn't be told if one of the two lookups fails
	ips, err := resolver.LookupIP(ctx, family.network("ip"), host)
	if err != nil {
		var dnsError *net.DNSError
		var addrError *net.AddrError
		if (errors.As(err, &dnsError) && dnsError.IsNotFound) || errors.As(err, &addrError) {
			// We get the same error if host doesn't exist and
			// if it only has addresses of the other address family
			return nil, ErrNoAddress
		}
		return nil, err
	}

	addrs := []net.IPAddr{}
	for _, ip := range ips {
		addrs = append(addrs, net.IPAddr{IP: ip})
	}
	return addrs, nil
}

func ProbeHTTP(
	ctx context.Context,
	target string,
	config Config,
	dnsCache *sync.Map,
	logger *slog.Logger,
) error {
	httpConfig := config.HTTP

	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}

	targetURL, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("could not parse target URL: %w", err)
	}

	_, addrErr := netip.ParseAddr(targetURL.Hostname())
	if addrErr != nil && !strings.HasSuffix(targetURL.Hostname(), ".") {
		// Make hostname fully qualified to prevent lookups with search domain,
		// an IP address is not a hostname and is used as it is
		if targetURL.Port() != "" {
			targetURL.Host = targetURL.Hostname() + ".:" + targetURL.Port()
		} else {
			targetURL.Host = targetURL.Hostname() + "."
		}
	}

	bindToDevice := func(network, address string, c syscall.RawConn) error {
		if config.BindInterface == "" {
			return nil
		}

		var errSock error
		err := c.Control((func(fd uintptr) {
			errSock = syscall.SetsockoptString(
				int(fd),
				syscall.SOL_SOCKET,
				syscall.SO_BINDTODEVICE,
				config.BindInterface,
			)
		}))
		if err != nil {
			return err
		}
		return errSock
	}

	resolverDialer := net.Dialer{
		Control: bindToDevice,
	}

	hostResolver := net.DefaultResolver
	if config.HostResolver != "" {
		hostResolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return resolverDialer.DialContext(ctx, "udp", config.HostResolver)
			},
		}
	}

	fallbackResolverMap := map[string]*net.Resolver{}
	for _, resolver := range config.FallbackResolvers {
		fallbackResolverMap[resolver] = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return resolverDialer.DialContext(ctx, "udp", resolver)
			},
		}
	}

	timeout, cancel := context.WithTimeout(ctx, config.Timeout)
	defer cancel()

	workingHostResolver := false

	cacheKey := dnsCacheKey{target, config.Family}

	addrs, err := lookupHost(timeout, hostResolver, targetURL.Hostname(), config.Family)
	if errors.Is(err, ErrNoAddress) {
		return err
	}
	if err != nil {
		var dnsError *net.DNSError
		if errors.As(err, &dnsError) && !dnsError.IsTimeout && dnsError.IsNotFound {
			// Host resolver returned NXDOMAIN, don't need to keep trying
			return ErrDNSNXDomain
		}
		logger.Warn(
			"Unable to resolve target with host DNS resolver",
			"interface",
			config.BindInterface,
			"target",
			target,
			"error",
			err.Error(),
		)

		servFails := 0
		fallbackSuccess := false
		for _, i := range rand.Perm(len(config.FallbackResolvers)) {
			cache, exists := dnsCache.Load(cacheKey)
			if exists {
				logger.Info(
					"Cache hit for target in internal DNS cache",
					"interface",
					config.BindInterface,
					"target",
					target,
				)

				switch v := cache.(type) {
				case []net.IPAddr:
					addrs = v
				}

				fallbackSuccess = true
				break
			} else {
				logger.Warn(
					"Cache miss for target in internal DNS cache",
					"interface",
					config.BindInterface,
					"target",
					target,
				)
			}

			var err error

			fallbackResolver := fallbackResolverMap[config.FallbackResolvers[i]]

			timeout, cancel := context.WithTimeout(ctx, config.Timeout)
			defer cancel()

			addrs, err = lookupHost(timeout, fallbackResolver, targetURL.Hostname(), config.Family)
			if errors.Is(err, ErrNoAddress) {
				return err
			}
			if err != nil {
				var dnsError *net.DNSError
				if errors.As(err, &dnsError) && !dnsError.IsTimeout {
					if dnsError.IsNotFound {
						// Fallback resolver returned NXDOMAIN, don't need to keep trying
						return ErrDNSNXDomain
					}

					if dnsError.IsTemporary && dnsError.Err == ErrDNSServerMisbehaving.Error() {
						// Fallback resolver returned a SERVFAIL
						servFails += 1
					}
				}
				logger.Error(
					"Error resolving target with fallback DNS resolver",
					"interface",
					config.BindInterface,
					"resolver",
					config.FallbackResolvers[i],
					"target",
					target,
					"error",
					err.Error(),
				)
			} else {
				logger.Error(
					"Resolved target with fallback DNS resolver",
					"interface",
					config.BindInterface,
					"resolver",
					config.FallbackResolvers[i],
					"target",
					target,
				)

				fallbackSuccess = true
				break
			}
		}

		if !fallbackSuccess {
			if servFails >= 1 {
				// We didn't get a successful response,
				// but did receive an error response
				// which probably means the network has connectivity
				return ErrDNSFallbackServFail
			}
			return ErrDNSResolutionImpossible
		}
	} else {
		workingHostResolver = true
	}

	if len(addrs) == 0 {
		return errors.New("No addresses found for hostname")
	}

	dnsCache.Store(cacheKey, addrs)

	httpDialer := net.Dialer{
		Timeout:   config.Timeout,
		DualStack: true,
		Control:   bindToDevice,
	}

	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !workingHostResolver {
				// When host resolver isn't working, we enter a degraded mode
				// where we dial a random IPv4 address (IPv6 if that is the
				// address family) from our internal DNS cache or from
				// fallback DNS resolver
				_, port, err := net.SplitHostPort(addr)
				if err != nil {
					logger.Error("Failed to split address", "addr", addr)
				} else {
					// Find a random address from address list and use it
					for _, i := range rand.Perm(len(addrs)) {
						ip := addrs[i].IP
						if (ip.To4() == nil) == (config.Family == FamilyIPv6) {
							addr = net.JoinHostPort(ip.String(), port)
							logger.Info(
								"Overriding IP address for probe",
								"interface",
								config.BindInterface,
								"target",
								target,
								"addr",
								addr,
							)
							break
						}
					}
				}
			}

			return httpDialer.DialContext(ctx, config.Family.network(network), addr)
		},
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Don't follow redirects
			return http.ErrUseLastResponse
		},
	}

	if config.Timeout > 0 {
		client.Timeout = config.Timeout
	}

	if httpConfig.Method == "" {
		httpConfig.Method = "GET"
	}

	request, err := http.NewRequest(httpConfig.Method, targetURL.String(), nil)
	if err != nil {
		return fmt.Errorf("error creating request: %w", err)
	}
	request = request.WithContext(ctx)

	request.Header.Set("User-Agent", userAgent)

	_, err = client.Do(request)
	if err != nil {
		logger.Info(
			"Error making HTTP request",
			"interface",
			config.BindInterface,
			"target",
			target,
			"error",
			err.Error(),
		)

		if errors.Is(err, context.DeadlineExceeded) {
			return ErrProbeTimeout
		}

		return err
	}

	return nil
}
