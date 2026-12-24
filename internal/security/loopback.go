package security

import (
	"net/netip"
	"strings"
)

// IsLoopbackHost identifies local development hosts without DNS resolution.
func IsLoopbackHost(host string) bool {
	if strings.ToLower(host) == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}
