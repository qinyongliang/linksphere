package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/qinyongliang/linksphere/internal/forward"
	protocoltypes "github.com/qinyongliang/linksphere/internal/protocol/types"
	"github.com/qinyongliang/linksphere/internal/store"
)

type mcpTunnelIDInput struct {
	TunnelID string `json:"tunnel_id"`
}
type mcpTunnelListInput struct {
	OrganizationID string `json:"organization_id"`
}
type mcpTunnelNetInfoInput struct {
	TargetID string `json:"target_id" jsonschema:"Machine ID whose egress interfaces should be reported; Agent-backed machines answer with their interface list."`
}
type mcpTunnelSaveInput struct {
	Transports      []string                 `json:"transports,omitempty" jsonschema:"Port transports: tcp, udp, or both. Defaults to tcp. UDP requires bastion or Agent endpoints."`
	Protocol        string                   `json:"protocol" jsonschema:"port or http."`
	HTTP            *forward.HTTPConfig      `json:"http,omitempty" jsonschema:"HTTP listeners (host defaults to 0.0.0.0), server and location blocks; all listeners share these routes and support WebSocket upgrades. Match modifiers: prefix, =, ^~, ~, ~*. Regex uses Go RE2."`
	OrganizationID  string                   `json:"organization_id"`
	Name            string                   `json:"name"`
	EntryTargetID   string                   `json:"entry_target_id,omitempty" jsonschema:"Entry machine ID; an empty HTTP entry selects the bastion, while an empty port-forward entry requires system administrator access."`
	ListenHost      string                   `json:"listen_host,omitempty" jsonschema:"Port forwarding bind IP, defaults to 0.0.0.0. HTTP bindings use http.listeners."`
	ListenPort      int                      `json:"listen_port,omitempty" jsonschema:"Required for port forwarding; HTTP bindings use http.listeners."`
	ExitTargetID    string                   `json:"exit_target_id,omitempty" jsonschema:"Port-forward exit machine ID; empty selects the bastion (system administrators only). HTTP location exits must be organization machines unless the caller is a system administrator. SSH jump chains are supported."`
	DestinationHost string                   `json:"destination_host,omitempty" jsonschema:"Destination resolved and accessed from the exit machine."`
	DestinationPort int                      `json:"destination_port,omitempty"`
	DurationSeconds int64                    `json:"duration_seconds,omitempty" jsonschema:"Duration per enable; 0 is permanent; maximum 365 days. Reconnecting does not reset expiration."`
	PortRules       []protocoltypes.PortRule `json:"port_rules,omitempty" jsonschema:"Multi-port rules (1-64). Each rule has id, listen_host, listen_port, transports (tcp/udp), destination_host, destination_port, optional listen_port_end (inclusive range such as 10000-11000, max 1024 ports), protocol (auto sniffs SOCKS5/SOCKS4/HTTP proxy incl. CONNECT, tcp is a raw stream, http and socks pin one proxy protocol) and egress. When port_rules is present listen_port is not required at the top level. egress selects how the exit machine opens the destination socket: host egress (default), a selected NIC via interface, an IPv6 allocation pool via ipv6_mode=pool with pool_start/pool_size/pool_mode, or an upstream socks5/http proxy via mode=proxy and proxy_url. Advanced egress requires an Agent exit machine; tunnel_net_info reports the interfaces an Agent can offer."`
}
type mcpTunnelUpdateInput struct {
	Transports      *[]string                 `json:"transports,omitempty"`
	Protocol        *string                   `json:"protocol,omitempty"`
	HTTP            *forward.HTTPConfig       `json:"http,omitempty"`
	TunnelID        string                    `json:"tunnel_id"`
	Name            *string                   `json:"name,omitempty"`
	EntryTargetID   *string                   `json:"entry_target_id,omitempty"`
	ListenHost      *string                   `json:"listen_host,omitempty"`
	ListenPort      *int                      `json:"listen_port,omitempty"`
	ExitTargetID    *string                   `json:"exit_target_id,omitempty"`
	DestinationHost *string                   `json:"destination_host,omitempty"`
	DestinationPort *int                      `json:"destination_port,omitempty"`
	DurationSeconds *int64                    `json:"duration_seconds,omitempty"`
	PortRules       *[]protocoltypes.PortRule `json:"port_rules,omitempty" jsonschema:"Replace the multi-port rule list (1-64). Each rule has id, listen_host, listen_port, transports (tcp/udp), destination_host, destination_port, optional listen_port_end (inclusive range, max 1024 ports) and egress; egress supports host egress, a selected NIC, an IPv6 allocation pool, or an upstream socks5/http proxy. Send an empty array to fall back to the single-port fields."`
}
type mcpTunnelOutput struct {
	Tunnel apiTunnel `json:"tunnel"`
}
type mcpTunnelsOutput struct {
	Tunnels []apiTunnel `json:"tunnels"`
}
type mcpTunnelTrafficInput struct {
	SourceIP string `json:"source_ip,omitempty" jsonschema:"Filter by IPv4 or IPv6 source address; unknown selects unavailable source addresses."`
	TunnelID string `json:"tunnel_id"`
	From     *int64 `json:"from,omitempty" jsonschema:"Inclusive Unix seconds; defaults to last 24 hours."`
	To       *int64 `json:"to,omitempty" jsonschema:"Exclusive Unix seconds; maximum range 31 days."`
}
type mcpTunnelTrafficOutput = tunnelTrafficStatistics

// Refresh the actor for every operation, including long-lived in-process MCP sessions.
func (a *App) tunnelActor(ctx context.Context, actor store.User) (store.User, error) {
	if err := a.ensureServices(ctx); err != nil {
		return store.User{}, err
	}
	user, err := a.store.Repository().GetUser(ctx, actor.ID)
	if err != nil {
		return store.User{}, err
	}
	if user.DisabledAt != nil || user.DeletedAt != nil {
		return store.User{}, errors.New("account disabled")
	}
	return user, nil
}
func (a *App) addMCPTunnelTools(s *mcp.Server, initialActor store.User) {
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_list", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, Description: "List persistent tunnel configurations and live status for an organization. Requires organization administrator access. Results identify the creator and latest enabling user."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelListInput) (*mcp.CallToolResult, mcpTunnelsOutput, error) {
			out := mcpTunnelsOutput{Tunnels: []apiTunnel{}}
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, out, err
			}
			if strings.TrimSpace(in.OrganizationID) == "" {
				return nil, out, errors.New("organization_id required")
			}
			if err := a.requireOrganizationAdmin(ctx, in.OrganizationID, actor); err != nil {
				return nil, out, err
			}
			out.Tunnels, err = a.listTunnelViews(ctx, actor, in.OrganizationID)
			if err != nil {
				return nil, out, err
			}
			if mcpTargetScopeFromContext(ctx).restricted() {
				filtered := make([]apiTunnel, 0, len(out.Tunnels))
				for _, item := range out.Tunnels {
					if a.requireMCPTunnelInScope(ctx, item.TunnelConfig) == nil {
						filtered = append(filtered, item)
					}
				}
				out.Tunnels = filtered
			}
			return nil, out, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_get", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, Description: "Get a tunnel configuration, creator, live connection counts, cumulative traffic, relay/direct state and actual ICE network interface/path diagnostics."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelIDInput) (*mcp.CallToolResult, mcpTunnelOutput, error) {
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			t, err := a.lookupTunnel(ctx, actor, in.TunnelID)
			if err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			return nil, mcpTunnelOutput{a.tunnelView(t)}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_create", Description: "Create a persistent port or HTTP forward, initially stopped. HTTP uses named server/host and location blocks with per-location exits, schemes and headers; a server-side entry is allowed, while server-side exits require a system administrator. Port uses destination_host/port and transports tcp/udp/both (default tcp). Protocol must be port or http. UDP requires bastion or Agent endpoints; SSH is TCP-only. Flow: client -> entry machine listening address -> exit machine -> destination. Entry/exit accept Agent or ordinary SSH machine IDs and SSH jump chains. Call tunnel_enable separately to start. Creator is always the authenticated user."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelSaveInput) (*mcp.CallToolResult, mcpTunnelOutput, error) {
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			t := store.Tunnel{OrganizationID: in.OrganizationID, CreatedBy: actor.ID, TunnelConfig: store.TunnelConfig{Protocol: in.Protocol, Transports: in.Transports, HTTP: in.HTTP, Name: in.Name, EntryTargetID: in.EntryTargetID, ListenHost: in.ListenHost, ListenPort: in.ListenPort, ExitTargetID: in.ExitTargetID, DestinationHost: in.DestinationHost, DestinationPort: in.DestinationPort, DurationSeconds: in.DurationSeconds, PortRules: in.PortRules}}
			if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			saved, err := a.saveManagedTunnel(ctx, actor, t)
			return nil, mcpTunnelOutput{saved}, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_update", Description: "Patch a tunnel configuration; omitted fields are retained. Organization and creator cannot be changed. Editing an enabled tunnel restarts it and closes existing connections; expiration is retained, and duration changes apply on the next enable."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelUpdateInput) (*mcp.CallToolResult, mcpTunnelOutput, error) {
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			t, err := a.managedTunnel(ctx, actor, in.TunnelID)
			if err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			if in.Protocol != nil {
				t.Protocol = *in.Protocol
				if t.Protocol == "http" {
					t.Transports = nil
				}
				if t.Protocol != "http" {
					t.HTTP = nil
				}
			}
			if in.Transports != nil {
				t.Transports = *in.Transports
			}
			if in.HTTP != nil {
				t.HTTP = in.HTTP
			}
			if in.Name != nil {
				t.Name = *in.Name
			}
			if in.EntryTargetID != nil {
				t.EntryTargetID = *in.EntryTargetID
			}
			if in.ListenHost != nil {
				t.ListenHost = *in.ListenHost
			}
			if in.ListenPort != nil {
				t.ListenPort = *in.ListenPort
			}
			if in.ExitTargetID != nil {
				t.ExitTargetID = *in.ExitTargetID
			}
			if in.DestinationHost != nil {
				t.DestinationHost = *in.DestinationHost
			}
			if in.DestinationPort != nil {
				t.DestinationPort = *in.DestinationPort
			}
			if in.DurationSeconds != nil {
				t.DurationSeconds = *in.DurationSeconds
			}
			if in.PortRules != nil {
				t.PortRules = *in.PortRules
			}
			if t.Protocol == "http" && (in.ListenHost != nil || in.ListenPort != nil) {
				return nil, mcpTunnelOutput{}, errors.New("configure HTTP bindings through http.listeners")
			}
			if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
				return nil, mcpTunnelOutput{}, err
			}
			saved, err := a.saveManagedTunnel(ctx, actor, t)
			return nil, mcpTunnelOutput{saved}, err
		})
	for _, operation := range []struct {
		name, description string
		enabled           bool
	}{
		{"tunnel_enable", "Enable or renew a tunnel using its configured duration. Renews expiration and closes existing connections when already enabled. Records the authenticated enabling user.", true},
		{"tunnel_stop", "Stop desired forwarding and retain configuration/history. Connected Agents reconcile; disconnected Agents continue cached local/direct rules until reconnect or absolute expiration. Legacy/server listeners close immediately.", false},
	} {
		mcp.AddTool(s, &mcp.Tool{Name: operation.name, Description: operation.description},
			func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelIDInput) (*mcp.CallToolResult, mcpTunnelOutput, error) {
				actor, err := a.tunnelActor(ctx, initialActor)
				if err != nil {
					return nil, mcpTunnelOutput{}, err
				}
				if strings.HasPrefix(in.TunnelID, "ssh-") {
					if operation.enabled {
						return nil, mcpTunnelOutput{}, errors.New("temporary SSH tunnels cannot be enabled; recreate them from the SSH client")
					}
					temporary, err := a.temporaryTunnel(ctx, actor, in.TunnelID)
					if err != nil {
						return nil, mcpTunnelOutput{}, err
					}
					if err := a.requireMCPTunnelInScope(ctx, temporary.config.TunnelConfig); err != nil {
						return nil, mcpTunnelOutput{}, err
					}
					view := a.tunnelView(temporary.config)
					temporary.stop()
					view.Enabled = false
					view.Status = "stopped"
					return nil, mcpTunnelOutput{view}, nil
				}
				t, err := a.managedTunnel(ctx, actor, in.TunnelID)
				if err != nil {
					return nil, mcpTunnelOutput{}, err
				}
				if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
					return nil, mcpTunnelOutput{}, err
				}
				saved, err := a.setManagedTunnelEnabled(ctx, actor, t, operation.enabled)
				return nil, mcpTunnelOutput{saved}, err
			})
	}
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_net_info", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, Description: "Report the egress network capability of one machine: hostname, platform, default IPv4/IPv6 source addresses, every interface with its addresses, and how extra IPv6 addresses can be carried. Read-only; use it to pick an egress interface, address family or IPv6 pool before saving a port rule. Machines reachable only over SSH report supported=false because interface discovery requires an Agent endpoint."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelNetInfoInput) (*mcp.CallToolResult, apiTargetNetInfo, error) {
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, apiTargetNetInfo{}, err
			}
			target, err := a.targetForUser(ctx, in.TargetID, actor)
			if err != nil {
				return nil, apiTargetNetInfo{}, err
			}
			if err := a.requireMCPTargetInScope(ctx, target); err != nil {
				return nil, apiTargetNetInfo{}, err
			}
			access, err := a.targetAccessForUser(ctx, target, actor)
			if err != nil {
				return nil, apiTargetNetInfo{}, err
			}
			if !access.Allows(store.RequestForward) {
				return nil, apiTargetNetInfo{}, errors.New("port forwarding is not allowed for this shared target")
			}
			out, err := a.targetNetInfo(ctx, target, nil)
			return nil, out, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_delete", Description: "Delete a persistent tunnel configuration and stop its active connections. Historical audit traffic remains retained."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelIDInput) (*mcp.CallToolResult, mcpOK, error) {
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, mcpOK{}, err
			}
			t, err := a.managedTunnel(ctx, actor, in.TunnelID)
			if err != nil {
				return nil, mcpOK{}, err
			}
			if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
				return nil, mcpOK{}, err
			}
			if err := a.store.Repository().DeleteTunnel(ctx, t.ID); err != nil {
				return nil, mcpOK{}, err
			}
			a.tunnels.stop(t.ID)
			return nil, mcpOK{OK: true}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tunnel_traffic", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, Description: "Get five-minute traffic buckets and per-source-IP statistics including relay/direct upload/download bytes, opened connections, peak concurrency and current active connections. Optionally filter by source_ip. Includes unflushed live counters; defaults to last 24 hours, maximum 31 days."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTunnelTrafficInput) (*mcp.CallToolResult, mcpTunnelTrafficOutput, error) {
			actor, err := a.tunnelActor(ctx, initialActor)
			if err != nil {
				return nil, mcpTunnelTrafficOutput{}, err
			}
			t, err := a.lookupTunnel(ctx, actor, in.TunnelID)
			if err != nil {
				return nil, mcpTunnelTrafficOutput{}, err
			}
			if err := a.requireMCPTunnelInScope(ctx, t.TunnelConfig); err != nil {
				return nil, mcpTunnelTrafficOutput{}, err
			}
			now := time.Now().Unix()
			to := now - now%300 + 300
			from := to - 24*3600
			if in.From != nil {
				from = *in.From
			}
			if in.To != nil {
				to = *in.To
			}
			if from < 0 || to <= from || to-from > 31*24*3600+300 {
				return nil, mcpTunnelTrafficOutput{}, errors.New("time range must be between 0 and 31 days")
			}
			from -= from % 300
			sourceIP, err := parseTunnelSourceFilter(in.SourceIP)
			if err != nil {
				return nil, mcpTunnelTrafficOutput{}, err
			}
			statistics, err := a.tunnelTrafficStatistics(ctx, t, from, to, sourceIP)
			return nil, statistics, err
		})
}
