// Package netguard keeps the server's outgoing requests to addresses that a
// user may enter (web pages to import, AI provider base URLs) on the public
// internet, so they can't be used to reach the server's own network (SSRF):
// loopback, private, link-local (cloud metadata at 169.254.169.254), CGNAT and
// other internal ranges are refused.
//
// The check runs in the dialer, on the address actually connected to, after
// DNS: it covers redirects and DNS rebinding. A client using it must not use a
// proxy, which would hide the destination from it.
package netguard

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// ErrBlocked is what a guarded dial returns for an address that isn't public.
var ErrBlocked = errors.New("address not allowed: not a public internet address")

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2001::/32"),      // Teredo, which tunnels to an IPv4 address
}

var (
	nat64  = netip.MustParsePrefix("64:ff9b::/96") // the last 32 bits are an IPv4 address
	sixTo4 = netip.MustParsePrefix("2002::/16")    // bits 16–48 are an IPv4 address
)

// PublicIP reports whether ip is an ordinary internet address.
func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	// IPv6 addresses that stand for an IPv4 one are as public as it is.
	if b := ip.As16(); nat64.Contains(ip) {
		return PublicIP(netip.AddrFrom4([4]byte(b[12:16])))
	} else if sixTo4.Contains(ip) {
		return PublicIP(netip.AddrFrom4([4]byte(b[2:6])))
	}
	return true
}

// control refuses a connection to an address that isn't public.
func control(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !PublicIP(ip) {
		return ErrBlocked
	}
	return nil
}

// Dialer returns a dialer that connects only to public addresses, or to any
// address when allowPrivate is set (for local testing, or a server whose
// admin wants to reach models on their own network).
func Dialer(allowPrivate bool) *net.Dialer {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		d.Control = control
	}
	return d
}
