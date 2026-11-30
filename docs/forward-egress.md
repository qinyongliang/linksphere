# Forwarding egress

Connection forwarding (port and HTTP) can choose **how the exit machine opens the
upstream socket**: the host routing table (default), a pinned network interface, a
pool of IPv6 source addresses, or an upstream SOCKS5/HTTP proxy. The option is set
per rule, so one configuration can listen on several ports with different egress
behaviour.

Nothing about the traffic path changes: the entry machine still listens, the exit
machine still dials, and both segments keep using the existing relay and P2P
channel. Only the final socket on the exit machine gains the source selection.

## Data model

The rule carries an optional egress selection:

    {
      "mode": "direct" | "proxy",
      "family": "auto" | "ipv4" | "ipv6" | "both",
      "interface": "eth0",
      "ipv6_mode": "host" | "interface" | "pool",
      "pool_start": "2001:db8:100::100",
      "pool_size": 64,
      "pool_mode": "rotate" | "sticky",
      "proxy_url": "socks5://proxy.example:1080"
    }

* "mode": "direct" (default) opens the socket from the exit host. "family" restricts
  resolution to IPv4, IPv6, both or lets the host decide ("auto").
* "interface" pins the socket to one NIC (Linux: SO_BINDTODEVICE). It is the answer
  for hosts with several uplinks.
* "ipv6_mode": "interface" uses the first global IPv6 address of that NIC as the
  source address; "host" leaves source selection to the kernel.
* "ipv6_mode": "pool" allocates a source address per connection from the contiguous
  range pool_start ... pool_start+pool_size-1. "pool_mode": "rotate" picks a random
  member every connection; "sticky" advances from the previous address by a random
  increment, which keeps a stable address per client while spreading clients over
  the prefix.
  When "interface" is also set, the pool follows that interface's current IPv6
  prefix. The prefix length is read from the interface address (or from a route
  for a point-to-point /128 link); it is not assumed to be /64. Only the bits
  below the prefix length are kept from "pool_start", so a delegated /56 or /60
  keeps its subnet and interface identifier as the pool offset. This is the
  supported setup for a PPPoE or DHCPv6 link whose delegated prefix changes while
  the tunnel is running. Leave "interface" empty for a static prefix that is
  routed to the host but not assigned to a local interface.
  In pool mode the interface is a prefix selector, not a socket binding: the
  allocated addresses live on lsv6pool and the source address selects the route.
* "mode": "proxy" tunnels the TCP connection through an upstream SOCKS5 or HTTP
  CONNECT proxy reachable from the exit machine. Credentials may be embedded in the
  URL. UDP is not tunnelled.

The default ("direct", "auto", "host") is serialised as an absent "egress" field.

## Multiple listen ports

A port-forward configuration may carry "port_rules". Each rule owns its listen
address, transports, destination and egress selection. Adding "listen_port_end"
turns the rule into an inclusive port range (for example 10000-11000): every port
in the range gets its own listener but shares the rule's route grants, destination
and egress, so a pool still allocates one source address per connection.

    {
      "protocol": "port",
      "port_rules": [
        {"id": "web", "listen_host": "0.0.0.0", "listen_port": 8888,
         "transports": ["tcp"], "destination_host": "192.0.2.10", "destination_port": 80,
         "egress": {"family": "both"}},
        {"id": "rot", "listen_host": "0.0.0.0", "listen_port": 9999,
         "transports": ["tcp"], "destination_host": "192.0.2.10", "destination_port": 443,
         "egress": {"family": "ipv6", "ipv6_mode": "pool",
                    "pool_start": "2001:db8:100::100", "pool_size": 64,
                    "pool_mode": "rotate"}},
        {"id": "seq", "listen_host": "0.0.0.0", "listen_port": 10000,
         "transports": ["tcp"], "destination_host": "192.0.2.10", "destination_port": 443,
         "egress": {"family": "ipv6", "ipv6_mode": "pool",
                    "pool_start": "2001:db8:100::100", "pool_size": 64,
                    "pool_mode": "sticky"}}
      ]
    }

Configurations saved before multi-port support keep using the single-port fields;
the server projects them onto one rule with the reserved id "port".

HTTP forwarding applies egress per location:

    {"id": "loc", "path": "/api", "scheme": "http", "host": "192.0.2.10", "port": 8080,
     "exit_target_id": "target-id", "egress": {"interface": "eth1", "family": "ipv4"}}

## Hosts that cannot run the Agent

A 32-bit router cannot host the Agent (its pure-Go SQLite has no 32-bit MIPS
build). Ship `gosshd-egress` there instead: a small forwarder that speaks SOCKS5
and HTTP CONNECT on one port and binds every outgoing connection to one network
device.

    gosshd-egress -listen 192.0.2.10:10801 -device pppoe-wan1 -family ipv4
    gosshd-egress -listen 192.0.2.10:10802 -device pppoe-wan2 -family ipv4

Because each connection is bound to its device, the kernel routes it out of that
interface by itself: no policy routing and no NAT rules are needed, and nothing
has to be re-applied after a PPPoE re-dial. Point the exit at it with proxy
egress:

    "egress": {"mode": "proxy", "proxy_url": "socks5h://192.0.2.10:10801"}

Use `-allow` to restrict which clients may use a listener, and `-family` to
force IPv4 or IPv6 for the outgoing connection.

## Runtime placement

| Egress capability | Where it runs | Requirement |
| --- | --- | --- |
| host default, family restriction | exit Agent or bastion | none |
| pinned interface | exit Agent or bastion | Linux (SO_BINDTODEVICE) |
| IPv6 pool | exit Agent or bastion | Linux, CAP_NET_ADMIN or pre-assigned addresses |
| upstream proxy | exit Agent or bastion | proxy reachable from the exit |

SSH-only exit machines cannot be queried for interfaces and do not expose the
socket, so advanced egress is rejected at save time. Keep the default egress for
those, or use SSH dynamic forwarding on that machine.

Pool allocation is process-local and keyed by (machine, pool_start, pool_mode,
interface). The exit Agent assigns each allocated address to a dedicated dummy
device (lsv6pool) so replies are delivered to the machine, then binds it as the
source address. The service needs CAP_NET_ADMIN (or a host-side service that
pre-assigns the addresses); an address that cannot be assigned fails the
connection with an explicit error instead of sending from a source that can never
receive a reply.

For a containerised bastion, grant the capability explicitly:

    services:
      gosshd-server:
        cap_add: ["NET_ADMIN"]

An interface-backed pool re-reads the interface at most every ten seconds. After a
PPPoE reconnect it moves the pool to the new prefix while keeping the configured
offset, so no configuration edit is needed. The pool members still live inside one
on-link /64: for a delegated /56 or /60, the subnet bits come from "pool_start"
and the interface identifier stays unchanged. Old addresses may remain on
lsv6pool until the device is recreated; they are not used for new connections.
When DHCPv6-PD puts the delegated route on a LAN interface while the WAN address
is a /128, pin the LAN interface (the one that carries the delegated prefix), not
the WAN link address.

## Console and MCP

* GET /api/targets/{id}/net returns the exit machine interfaces, addresses and
  default source addresses, or supported:false when the endpoint is not an Agent.
* MCP: tunnel_create and tunnel_update accept port_rules (with per-rule egress) and
  tunnel_net_info lists a machine egress interfaces so an assistant can pick one.

## Validation summary

* every rule validates its egress with the same rules the exit machine applies;
* non-default egress requires an Agent exit machine;
* listen host/port pairs must be unique per configuration, including overlap
  between a range and any other rule on the same host;
* UDP needs a non-SSH exit;
* proxy egress cannot be combined with an interface or IPv6 pool selection.

## Limitations

* A port range is capped at 1024 ports per rule. Every port in the range binds its
  own listener but shares the rule route grants, destination and egress selection;
  the status line folds them back into "host:10000-11000".
* Interface binding and IPv6 pools require a Linux exit (SO_BINDTODEVICE and
  IPV6_FREEBIND). Other platforms accept the default host egress only.
* Pool addresses are assigned to the lsv6pool dummy device on the exit machine;
  the Agent never adds routes and never touches other interfaces. Removing the
  dummy device releases every allocated address.
* The sticky allocation cursor is per process; an Agent restart restarts the
  sequence at the pool base.
* Proxy egress is TCP-only and carries no UDP forwarding.
