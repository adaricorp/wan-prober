package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/adaricorp/wan-prober/probe"
	"go.yaml.in/yaml/v3"
)

// Flags of go test are hidden while init() runs, as it exits on unknown flags
var testArgs = func() []string {
	args := os.Args
	os.Args = args[:1]
	return args
}()

// Probers which are set by the tests
var probeError, probeStatus probe.ProbeFn

func TestMain(m *testing.M) {
	os.Args = testArgs

	// TestRefusedConfig starts this binary again to run the program
	if os.Getenv("TEST_RUN_MAIN") != "" {
		main()
		return
	}

	slogLevel.Set(slog.LevelError + 1)

	// Added before any test runs, as the program which TestStatus starts reads
	// probers until the end
	for name, prober := range map[string]*probe.ProbeFn{"error": &probeError, "status": &probeStatus} {
		probers[name] = func(
			ctx context.Context, target string, config probe.Config, dnsCache *sync.Map, logger *slog.Logger,
		) error {
			return (*prober)(ctx, target, config, dnsCache, logger)
		}
	}

	os.Exit(m.Run())
}

func TestInterfaceFamily(t *testing.T) {
	tests := []struct {
		config string
		want   probe.Family
		valid  bool
	}{
		{`{name: eth0}`, "", true},
		{`{name: eth0, family: ipv4}`, probe.FamilyIPv4, true},
		{`{name: eth0, family: ipv6}`, probe.FamilyIPv6, true},
		{`{name: eth0, family: IPv6}`, "", false},
		{`{name: eth0, family: inet6}`, "", false},
		{`{name: eth0, family: 6}`, "", false},
		{`{name: eth0, family: ""}`, "", false},
		{`{name: eth0, family: [ipv4, ipv6]}`, "", false},
	}
	for _, test := range tests {
		iface := Interface{}
		err := yaml.Unmarshal([]byte(test.config), &iface)
		if (err == nil) != test.valid {
			t.Errorf("%s: got error %v, want valid %t", test.config, err, test.valid)
		}
		if iface.Family != test.want {
			t.Errorf("%s: got family %q, want %q", test.config, iface.Family, test.want)
		}
	}
}

func TestInterfaceDuplicates(t *testing.T) {
	tests := []struct {
		a, b Interface
		want bool
	}{
		{Interface{Name: "eth0"}, Interface{Name: "eth1"}, false},
		{Interface{Name: "eth0"}, Interface{Name: "eth0"}, true},
		{Interface{Name: "eth0"}, Interface{Name: "eth0", Family: "ipv4"}, true},
		{Interface{Name: "eth0"}, Interface{Name: "eth0", Family: "ipv6"}, true},
		{Interface{Name: "eth0", Family: "ipv4"}, Interface{Name: "eth0", Family: "ipv4"}, true},
		{Interface{Name: "eth0", Family: "ipv6"}, Interface{Name: "eth0", Family: "ipv6"}, true},
		{Interface{Name: "eth0", Family: "ipv4"}, Interface{Name: "eth0", Family: "ipv6"}, false},
		{Interface{Name: "eth0", Family: "ipv4"}, Interface{Name: "eth1", Family: "ipv4"}, false},
	}
	for _, test := range tests {
		if got := test.a.duplicates(test.b); got != test.want {
			t.Errorf("%v and %v: got %t, want %t", test.a, test.b, got, test.want)
		}
		if got := test.b.duplicates(test.a); got != test.want {
			t.Errorf("%v and %v: got %t, want %t", test.b, test.a, got, test.want)
		}
	}
}

// Runs the whole program with configurations which it refuses at start
func TestRefusedConfig(t *testing.T) {
	tests := []struct {
		interfaces string
		want       string
	}{
		{`[{name: eth0}, {name: eth1}, {name: eth0}]`, "Interface is defined more than once"},
		{`[{name: eth0}, {name: eth0, family: ipv6}]`, "Interface is defined more than once"},
		{
			`[{name: eth0, family: ipv4}, {name: eth0, family: ipv6}, {name: eth0, family: ipv4}]`,
			"Interface is defined more than once",
		},
		{`[{name: eth0, family: inet6}]`, "Couldn't parse configuration file"},
	}
	for _, test := range tests {
		configFile := filepath.Join(t.TempDir(), "wan-prober.yml")
		if err := os.WriteFile(configFile, []byte("interfaces: "+test.interfaces), 0o600); err != nil {
			t.Fatal(err)
		}

		// Only ends by itself if the configuration is refused
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0])
		cmd.Env = append(
			os.Environ(),
			"TEST_RUN_MAIN=1",
			"WAN_PROBER_CONFIG_FILE="+configFile,
			"WAN_PROBER_HTTP_LISTEN_ADDRESS=127.0.0.1:0",
		)
		output, err := cmd.CombinedOutput()
		cancel()

		if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(output), test.want) {
			t.Errorf("%s: got %v, want exit status 1 and %q: %s", test.interfaces, err, test.want, output)
		}
	}
}

func TestProbeInterface(t *testing.T) {
	families := []probe.Family{"", probe.FamilyIPv4, probe.FamilyIPv6}

	tests := []struct {
		name string
		// Result of the first attempt, if it differs
		first error
		// Result of each target
		errs []error
		// Families for which the interface is healthy
		healthy []probe.Family
		// Families for which there is no address
		noAddress []probe.Family
	}{
		{"success", nil, []error{nil}, families, nil},
		{"timeout", nil, []error{probe.ErrProbeTimeout}, nil, nil},
		{"resolvers unreachable", nil, []error{probe.ErrDNSResolutionImpossible}, nil, nil},
		{"network down", nil, []error{syscall.ENETDOWN}, nil, nil},
		{"network unreachable", nil, []error{syscall.ENETUNREACH}, nil, nil},
		{"host unreachable", nil, []error{syscall.EHOSTUNREACH}, families[:1], nil},
		{"prohibited", nil, []error{syscall.EACCES}, families[:1], nil},
		{"connection refused", nil, []error{syscall.ECONNREFUSED}, families, nil},
		{"timeout after refused", syscall.ECONNREFUSED, []error{probe.ErrProbeTimeout}, nil, nil},
		{"no such host", nil, []error{probe.ErrDNSNXDomain}, families, nil},
		{"no address", nil, []error{probe.ErrNoAddress, probe.ErrNoAddress}, families, families[1:]},
		{"no address and success", nil, []error{probe.ErrNoAddress, nil}, families, nil},
		{"no address and timeout", nil, []error{probe.ErrNoAddress, probe.ErrProbeTimeout}, nil, nil},
		{"no address and refused", nil, []error{probe.ErrNoAddress, syscall.ECONNREFUSED}, families, nil},
		{"no address after timeout", probe.ErrProbeTimeout, []error{probe.ErrNoAddress}, families, families[1:]},
	}

	defaultLogger := logger
	t.Cleanup(func() { logger = defaultLogger })

	for _, test := range tests {
		config := Config{
			ProbeConfiguration: ProbeConfiguration{
				MinInterval: time.Hour,
				Timeout:     time.Millisecond,
				Attempts:    2,
			},
		}
		errs := map[string]error{}
		for i, err := range test.errs {
			target := string(rune('a' + i))
			errs[target] = err
			config.Targets = append(config.Targets, Target{Host: target, Probe: "error"})
		}

		for _, family := range families {
			first := test.first
			probeError = func(
				_ context.Context, target string, config probe.Config, _ *sync.Map, logger *slog.Logger,
			) error {
				logger.Info("Prober of the test")
				if config.Family != family {
					t.Errorf("%s with family %q: probed with family %q", test.name, family, config.Family)
				}
				if err := first; err != nil {
					first = nil
					return err
				}
				return errs[target]
			}

			logs := bytes.Buffer{}
			logger = slog.New(slog.NewTextHandler(&logs, nil))

			// Sleeps after the first round until the tests are done
			channel := make(chan InterfaceStatus)
			go probeInterface(context.Background(), channel, config, Interface{Name: "eth0", Family: family})
			status := <-channel

			want := InterfaceStatus{
				InterfaceStatusKey: InterfaceStatusKey{"eth0", family},
				Healthy:            slices.Contains(test.healthy, family),
				NoAddress:          slices.Contains(test.noAddress, family),
			}
			if status != want {
				t.Errorf("%s with family %q: got %+v, want %+v", test.name, family, status, want)
			}

			// Family is on every line, or on none if it isn't configured
			for line := range strings.Lines(logs.String()) {
				_, field, found := strings.Cut(line, " family=")
				if found != (family != "") || !strings.HasPrefix(field, string(family)) {
					t.Errorf("%s with family %q: got log line %s", test.name, family, line)
				}
			}
		}
	}
}

// Runs the whole program, with a prober that returns what the test wants
func TestStatus(t *testing.T) {
	if probeStatus != nil {
		t.Skip("program is still running and can't be started again")
	}

	var mu sync.Mutex
	result := probe.ErrProbeTimeout
	setResult := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		result = err
	}

	secondRound := atomic.Bool{}
	probeStatus = func(
		ctx context.Context, _ string, config probe.Config, _ *sync.Map, _ *slog.Logger,
	) error {
		if config.BindInterface == "eth2" {
			// Second round never ends, so that the first status is kept
			if secondRound.Swap(true) {
				<-ctx.Done()
			}
			return probe.ErrNoAddress
		}
		if config.Family != probe.FamilyIPv6 {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		return result
	}

	*httpListenAddress = "127.0.0.1:0"
	*configFilePath = filepath.Join(t.TempDir(), "wan-prober.yml")
	if err := os.WriteFile(*configFilePath, []byte(`
probe_config: {min_interval: 1ms, timeout: 1ms, attempts: 1}
interfaces:
  - {name: eth0}
  - {name: eth1, family: ipv4}
  - {name: eth1, family: ipv6}
  - {name: eth2, family: ipv6}
targets:
  - {host: target, probe: status}
`), 0o600); err != nil {
		t.Fatal(err)
	}

	go main()

	// Wait until the status of an interface matches, all fields are checked
	// as other programs rely on them
	wait := func(want string) InterfaceStatusResponse {
		t.Helper()

		re := regexp.MustCompile("^" + want + "$")
		items := []json.RawMessage{}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			w := httptest.NewRecorder()
			http.DefaultServeMux.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
			if w.Code != http.StatusOK {
				continue
			}
			if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if re.Match(item) {
					status := InterfaceStatusResponse{}
					if err := json.Unmarshal(item, &status); err != nil {
						t.Fatal(err)
					}
					return status
				}
			}
		}
		t.Fatalf("status has no item %s: %s", want, items)
		return InterfaceStatusResponse{}
	}

	wait(`{"name":"eth0","healthy":true,"last_probe":\d+,"last_change":\d+}`)
	wait(`{"name":"eth1","healthy":true,"last_probe":\d+,"last_change":\d+,"family":"ipv4"}`)
	wait(`{"name":"eth2","healthy":true,"last_probe":\d+,"last_change":\d+,"family":"ipv6","no_address":true}`)
	unhealthy := wait(`{"name":"eth1","healthy":false,"last_probe":\d+,"last_change":\d+,"family":"ipv6"}`)

	// Health doesn't change while there is no address
	setResult(probe.ErrNoAddress)
	noAddress := InterfaceStatusResponse{}
	for deadline := time.Now().Add(30 * time.Second); noAddress.LastProbe <= unhealthy.LastChange; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("last probe is still %d", noAddress.LastProbe)
		}
		noAddress = wait(`{"name":"eth1","healthy":false,"last_probe":\d+,"last_change":\d+,"family":"ipv6","no_address":true}`)
	}
	if noAddress.LastChange != unhealthy.LastChange {
		t.Errorf("last change moved from %d to %d without an address", unhealthy.LastChange, noAddress.LastChange)
	}

	setResult(nil)
	healthy := wait(`{"name":"eth1","healthy":true,"last_probe":\d+,"last_change":\d+,"family":"ipv6"}`)
	if healthy.LastChange <= unhealthy.LastChange {
		t.Errorf("last change is still %d after interface became healthy", healthy.LastChange)
	}
}
