# wan-prober

This tool can periodically check the health of an internet connection
by probing targets on the internet and monitoring for responses.
It provides an HTTP API for checking the current health of the configured internet connections.

## Downloading

Download prebuilt binaries from [GitHub](https://github.com/adaricorp/wan-prober/releases/latest).

## Configuring

A configuration file must be provided which configures which interfaces to probe and which targets to probe.
An [example config](https://github.com/adaricorp/wan-prober/blob/main/sample-configs/wan-prober.yml)
is provided to show the format.

A target can be an `http://` or `https://` URL, a hostname or an IP address. An IPv6 address needs brackets, as in `http://[2001:db8::1]`.

An interface is checked with IPv4 or IPv6, whichever connects first. To check only one address family, set `family`
to `ipv4` or `ipv6`. An interface can be listed twice, once for each address family. This needs version 0.0.3 or later:
an older version ignores `family`, and doesn't start if an interface is listed twice.
With `family` set, a target also counts as unreachable if connecting to it fails with `no route to host` or `permission denied`,
for example because a router answers that the host is unreachable or that access is prohibited.

Probes are bound to the interface but not to a source address. The kernel picks the address, for IPv6 also one of
another interface, so a routing rule which only matches a source address may not be enough. Use a rule which matches
the outgoing interface.

## Status

The HTTP API returns a list with one item for each configured interface whose first check has finished, in no
particular order. An interface which is listed twice has two items with the same `name`, so use `family` as well.

| Field | Value |
|---|---|
| `name` | Interface name |
| `healthy` | `false` if every target was unreachable in the latest check, leaving out targets which failed in another way, such as a refused connection or a hostname which doesn't exist. If all of them failed in another way, it is `true` |
| `last_probe` | Unix time of the latest check |
| `last_change` | Unix time when `healthy` last changed |
| `family` | `ipv4` or `ipv6`, left out if the interface has no `family` configured |
| `no_address` | `true` if no target had an address of this `family` in the latest check, otherwise left out. A hostname which doesn't exist counts as having none. `healthy` and `last_change` stay as they were, as nothing was checked. If this is the first check, `healthy` is `true` |

## Running

To run wan-prober with a configuration file at `/etc/wan-prober.yml` that has an HTTP API server
listening on `localhost:8020`:

```
wan_prober \
    --config-file /etc/wan-prober.yml \
    --http-listen-address localhost:8020
```

It is also possible to configure wan-prober by using environment variables:

```
WAN_PROBER_CONFIG_FILE="/etc/wan-prober.yml" wan_prober
```
