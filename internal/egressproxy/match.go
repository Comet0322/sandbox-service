package egressproxy

import "strings"

// normalizeHost lowers a host name and drops one trailing dot, as the
// service normalises a sandbox's domains.
func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// Allowed reports whether host is on the sandbox's domain list. An entry
// matches the host exactly; "*.a.com" matches any subdomain of a.com, at
// any depth, but not a.com itself (OpenSandbox's rule). Case and a trailing
// dot are ignored on both sides.
func Allowed(domains []string, host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	for _, d := range domains {
		d = normalizeHost(d)
		if suffix, ok := strings.CutPrefix(d, "*."); ok {
			if suffix != "" && strings.HasSuffix(h, "."+suffix) {
				return true
			}
			continue
		}
		if d == h {
			return true
		}
	}
	return false
}
