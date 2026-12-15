package safehttp

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// A host is either an unmapped IP or a lowercase DNS name without its root dot.
type host struct {
	ip  netip.Addr
	dns string
}

func parseHost(s string) (host, bool) {
	ip, err := netip.ParseAddr(s)
	if err == nil {
		return host{ip: ip.Unmap()}, ip.Zone() == ""
	}
	s = strings.TrimSuffix(s, ".")
	if len(s) > 253 {
		return host{}, false
	}
	// Require a non-numeric final label so malformed IP literals never become
	// suffix rules or DNS lookups.
	var numeric bool
	for label := range strings.SplitSeq(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return host{}, false
		}
		numeric = true
		for _, c := range label {
			if c >= '0' && c <= '9' {
				continue
			}
			numeric = false
			if c != '-' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
				return host{}, false
			}
		}
	}
	return host{dns: strings.ToLower(s)}, !numeric
}

func (t *policyTransport) allows(h host) bool {
	if t.allowed == nil {
		return true
	}
	for _, entry := range t.allowed {
		if h == entry || entry.dns != "" && strings.HasSuffix(h.dns, "."+entry.dns) {
			return true
		}
	}
	return false
}

type origin struct {
	scheme string
	host   host
	port   string
}

func parseOrigin(u *url.URL) (origin, error) {
	if u == nil || u.Opaque != "" || u.User != nil {
		return origin{}, ErrBlocked
	}
	o := origin{scheme: strings.ToLower(u.Scheme)}
	switch o.scheme {
	case "http":
		o.port = "80"
	case "https":
		o.port = "443"
	default:
		return origin{}, ErrBlocked
	}
	name := u.Hostname()
	h, ok := parseHost(name)
	if !ok {
		return origin{}, ErrBlocked
	}
	o.host = h
	// Hostname and Port alone can hide an empty port or invalid brackets.
	authority := name
	if strings.Contains(name, ":") {
		authority = "[" + name + "]"
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return origin{}, ErrBlocked
		}
		o.port = strconv.Itoa(int(n))
		authority = net.JoinHostPort(name, port)
	}
	if authority != u.Host {
		return origin{}, ErrBlocked
	}
	return o, nil
}

// Exclude the IANA special-purpose registries, including their globally
// reachable assignments. IPv6 outside 2000::/3 is not ordinary global unicast.
var (
	ipv4Special = mustPrefixes(
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"192.175.48.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4",
	)
	ipv6GlobalUnicast = netip.MustParsePrefix("2000::/3")
	ipv6Special       = mustPrefixes(
		"2001::/23", "2001:db8::/32", "2002::/16", "2620:4f:8000::/48", "3fff::/20",
	)
)

func mustPrefixes(values ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(values))
	for i, value := range values {
		out[i] = netip.MustParsePrefix(value)
	}
	return out
}

func isPublicAddr(addr netip.Addr) bool {
	special := ipv4Special
	if !addr.Is4() {
		if !ipv6GlobalUnicast.Contains(addr) {
			return false
		}
		special = ipv6Special
	}
	for _, prefix := range special {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
