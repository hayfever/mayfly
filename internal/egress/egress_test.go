package egress

import (
	"strings"
	"testing"
)

func TestValidateAccepts(t *testing.T) {
	cases := []struct {
		name   string
		cidr   string
		except []string
	}{
		{"no except", "203.0.113.0/24", nil},
		{"empty except", "203.0.113.0/24", []string{}},
		{"ipv4 subnet", "0.0.0.0/0", []string{"10.0.0.0/8", "192.168.0.0/16", "169.254.0.0/16"}},
		{"ipv4 host", "203.0.113.0/24", []string{"203.0.113.7/32"}},
		{"ipv6 subnet", "2001:db8::/32", []string{"2001:db8:1::/48", "2001:db8::1/128"}},
		{"ipv6 default route", "::/0", []string{"fc00::/7", "fe80::/10"}},
		{"unmasked host bits", "203.0.113.99/24", []string{"203.0.113.128/25"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if field, err := Validate(tc.cidr, tc.except); err != nil {
				t.Fatalf("%s: %v", field, err)
			}
		})
	}
}

func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name   string
		cidr   string
		except []string
		field  string
		want   string
	}{
		{"empty cidr", "", nil, "cidr", "empty"},
		{"bad cidr", "10.0.0.0/33", nil, "cidr", "prefix"},
		{"padded cidr", " 10.0.0.0/8", nil, "cidr", "whitespace"},
		{"bad except", "10.0.0.0/8", []string{"nope"}, "except[0]", "ParsePrefix"},
		{"padded except", "10.0.0.0/8", []string{"10.1.0.0/16 "}, "except[0]", "whitespace"},
		{"empty except entry", "10.0.0.0/8", []string{""}, "except[0]", "empty"},
		{"family mismatch", "10.0.0.0/8", []string{"2001:db8::/32"}, "except[0]", "family"},
		{"equal prefix", "10.0.0.0/8", []string{"10.0.0.0/8"}, "except[0]", "narrower"},
		{"wider prefix", "10.1.0.0/16", []string{"10.0.0.0/8"}, "except[0]", "narrower"},
		{"outside cidr", "10.1.0.0/16", []string{"10.2.0.0/24"}, "except[0]", "not inside"},
		{"second entry", "10.1.0.0/16", []string{"10.1.1.0/24", "10.9.0.0/24"}, "except[1]", "not inside"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			field, err := Validate(tc.cidr, tc.except)
			if err == nil {
				t.Fatal("accepted")
			}
			if field != tc.field {
				t.Fatalf("field = %q, want %q", field, tc.field)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}
