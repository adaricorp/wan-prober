package probe

import (
	"fmt"
	"time"
)

// Address family a probe is limited to, empty for no limit
type Family string

const (
	FamilyIPv4 Family = "ipv4"
	FamilyIPv6 Family = "ipv6"
)

func (f *Family) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	switch Family(s) {
	case FamilyIPv4, FamilyIPv6:
		*f = Family(s)
		return nil
	}
	return fmt.Errorf("address family must be ipv4 or ipv6, not %q", s)
}

// Limit a network such as "tcp" to the address family
func (f Family) network(network string) string {
	switch f {
	case FamilyIPv4:
		return network + "4"
	case FamilyIPv6:
		return network + "6"
	}
	return network
}

type Config struct {
	BindInterface     string
	Family            Family
	HostResolver      string
	FallbackResolvers []string
	Timeout           time.Duration
	HTTP              HTTPProbe
}

type HTTPProbe struct {
	Method string
}
