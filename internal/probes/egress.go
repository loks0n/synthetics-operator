package probes

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"
)

// ErrTargetDenied is returned, wrapped in the dial error, when a probe would
// connect to an address inside a denied network.
var ErrTargetDenied = errors.New("target address is in a denied network")

// privateNetworks are the ranges a public target never resolves to: private,
// loopback, link-local (including cloud metadata), CGNAT and unspecified.
func privateNetworks() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
	}
}

// Egress decides which addresses probes may connect to and which TLS 1.2
// cipher suites an HTTP probe offers. The zero value allows everything and
// offers Go's defaults, which is what a cluster probing its own services needs.
type Egress struct {
	Denied []netip.Prefix
	// CipherSuites replaces Go's TLS 1.2 list, which changes the ClientHello and
	// with it the client's TLS fingerprint (JA3/JA4). A CDN that blocks a stock
	// Go fingerprint during an attack then leaves probes alone. Go does not let
	// TLS 1.3 suites be chosen, so they are always offered.
	CipherSuites []uint16
}

// ParseCipherSuites reads a comma-separated list of Go cipher suite names, such
// as TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256. Only secure suites that TLS 1.2 can
// negotiate are accepted.
func ParseCipherSuites(value string) ([]uint16, error) {
	known := map[string]uint16{}
	for _, suite := range tls.CipherSuites() {
		if slices.Contains(suite.SupportedVersions, tls.VersionTLS12) {
			known[suite.Name] = suite.ID
		}
	}
	var suites []uint16
	for entry := range strings.SplitSeq(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, ok := known[entry]
		if !ok {
			return nil, fmt.Errorf("cipher suite %q is not a secure TLS 1.2 suite", entry)
		}
		suites = append(suites, id)
	}
	return suites, nil
}

// ParseDeniedNetworks reads a comma-separated list of CIDRs, where `private`
// stands for the private, loopback, link-local, CGNAT and unspecified ranges.
func ParseDeniedNetworks(value string) ([]netip.Prefix, error) {
	var denied []netip.Prefix
	for entry := range strings.SplitSeq(value, ",") {
		entry = strings.TrimSpace(entry)
		switch entry {
		case "":
			continue
		case "private":
			denied = append(denied, privateNetworks()...)
		default:
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("denied network %q: %w", entry, err)
			}
			denied = append(denied, prefix.Masked())
		}
	}
	return denied, nil
}

// dialer returns a net.Dialer that refuses denied addresses. The check runs on
// the resolved address of every connection, so a hostname that resolves into
// a denied network, a redirect to one, and DNS rebinding are all refused.
func (e Egress) dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second, Control: e.control}
}

func (e Egress) control(_, address string, _ syscall.RawConn) error {
	if len(e.Denied) == 0 {
		return nil
	}
	addressPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("parse dial address %q: %w", address, err)
	}
	ip := addressPort.Addr().WithZone("").Unmap()
	addresses := []netip.Addr{ip}
	// An IPv4-compatible address (::a.b.c.d) embeds an IPv4 address too, so it
	// is checked in both forms: a denied IPv4 range covers it as it covers ::ffff:a.b.c.d.
	if ip.Is6() && netip.MustParsePrefix("::/96").Contains(ip) {
		bytes := ip.As16()
		addresses = append(addresses, netip.AddrFrom4([4]byte(bytes[12:])))
	}
	for _, prefix := range e.Denied {
		if slices.ContainsFunc(addresses, prefix.Contains) {
			return fmt.Errorf("%w: %s", ErrTargetDenied, ip)
		}
	}
	return nil
}
