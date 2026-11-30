//go:build !linux

package egress

import "net"

func interfaceIPv6RoutePrefix(string) *net.IPNet { return nil }

func interfaceIPv6DelegatedPrefix(string) *net.IPNet { return nil }
