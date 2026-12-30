package main

import (
	"fmt"
	"net/netip"
	"time"

	"github.com/adaricorp/wan-prober/probe"
)

type Config struct {
	ProbeConfiguration ProbeConfiguration `yaml:"probe_config"`
	Interfaces         []Interface        `yaml:"interfaces"`
	Targets            []Target           `yaml:"targets"`
	HostResolver       *AddrPort          `yaml:"host_resolver"`
	FallbackResolvers  []AddrPort         `yaml:"fallback_resolvers"`
}

type ProbeConfiguration struct {
	MinInterval time.Duration `yaml:"min_interval"`
	Timeout     time.Duration `yaml:"timeout"`
	Attempts    int           `yaml:"attempts"`
}

type Interface struct {
	Name        string       `yaml:"name"`
	Description string       `yaml:"description"`
	Family      probe.Family `yaml:"family"`
}

// An interface can only be defined twice if one is for IPv4 and one is for IPv6
func (i Interface) duplicates(other Interface) bool {
	return i.Name == other.Name &&
		(i.Family == other.Family || i.Family == "" || other.Family == "")
}

type Target struct {
	Host  string `yaml:"host"`
	Probe string `yaml:"probe"`
}

type AddrPort struct {
	netip.AddrPort
}

func (a *AddrPort) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	addrPort, err := netip.ParseAddrPort(s)
	if err != nil {
		return fmt.Errorf("Could not parse address port: %s", s)
	}
	*a = AddrPort{addrPort}
	return nil
}

type InterfaceStatusKey struct {
	Name   string
	Family probe.Family
}

type InterfaceStatus struct {
	InterfaceStatusKey
	Healthy   bool
	NoAddress bool
}

type InterfaceStatusResponse struct {
	Name       string `json:"name,"`
	Healthy    bool   `json:"healthy,"`
	LastProbe  int64  `json:"last_probe,"`
	LastChange int64  `json:"last_change,"`

	// Only for an interface which has an address family configured
	Family    probe.Family `json:"family,omitempty"`
	NoAddress bool         `json:"no_address,omitempty"`
}
