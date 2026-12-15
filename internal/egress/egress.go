// Package egress validates egress allowlist entries. One entry allows a CIDR
// and may exclude narrower subnets inside it; Kubernetes renders the pair as
// a NetworkPolicy IPBlock with except entries.
package egress

import (
	"fmt"
	"net/netip"
	"strings"
)

// Validate checks one entry: cidr must parse, and every except value must be
// a narrower CIDR of the same IP family inside cidr. It returns the offending
// field suffix ("cidr" or "except[1]") with the reason, so a caller reports
// the full path, such as runtime.egress[0].except[1].
func Validate(cidr string, except []string) (string, error) {
	base, err := parse(cidr)
	if err != nil {
		return "cidr", err
	}
	for i, raw := range except {
		field := fmt.Sprintf("except[%d]", i)
		sub, err := parse(raw)
		if err != nil {
			return field, err
		}
		if err := contained(base, sub); err != nil {
			return field, err
		}
	}
	return "", nil
}

// parse accepts a CIDR with no surrounding whitespace.
func parse(raw string) (netip.Prefix, error) {
	if raw == "" {
		return netip.Prefix{}, fmt.Errorf("CIDR is empty")
	}
	if trimmed := strings.TrimSpace(raw); trimmed != raw {
		return netip.Prefix{}, fmt.Errorf("%q must not have surrounding whitespace", raw)
	}
	prefix, err := netip.ParsePrefix(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	return prefix, nil
}

// contained checks that sub is strictly narrower than base and lies inside
// it. Kubernetes rejects an except entry equal to or wider than its CIDR.
func contained(base, sub netip.Prefix) error {
	if base.Addr().Is4() != sub.Addr().Is4() {
		return fmt.Errorf("%s is a different IP family than %s", sub, base)
	}
	if sub.Bits() <= base.Bits() {
		return fmt.Errorf("%s must be narrower than %s", sub, base)
	}
	if !base.Masked().Contains(sub.Masked().Addr()) {
		return fmt.Errorf("%s is not inside %s", sub, base)
	}
	return nil
}
