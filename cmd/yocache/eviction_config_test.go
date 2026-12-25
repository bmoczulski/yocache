package main

import "testing"

func TestParseEvictionPolicy(t *testing.T) {
	for _, c := range []struct {
		spec, name, kind string
		weighted         bool
		maxAge           string
	}{
		{spec: "lru", name: "lru"},
		{spec: "lru-sstate", name: "lru-sstate", kind: "sstate"},
		{spec: "lru-downloads", name: "lru-downloads", kind: "downloads"},
		{spec: "weighted-lru-sstate", name: "weighted-lru-sstate", kind: "sstate", weighted: true},
		{spec: "max-age:P6M", name: "max-age", maxAge: "P6M"},
		{spec: "max-age-sstate:26w", name: "max-age-sstate", kind: "sstate", maxAge: "26w"},
		{spec: "max-age-downloads:180d", name: "max-age-downloads", kind: "downloads", maxAge: "180d"},
	} {
		p, err := parseEvictionPolicy(c.spec)
		if err != nil {
			t.Errorf("%s: %v", c.spec, err)
			continue
		}
		age := ""
		if p.maxAge != nil {
			age = p.maxAge.String()
		}
		// Name is a metrics label, so it must not carry the value.
		if p.Name() != c.name || p.kind != c.kind || p.weighted != c.weighted || age != c.maxAge {
			t.Errorf("%s = %s %+v (max age %q)", c.spec, p.Name(), p, age)
		}
	}
}

func TestParseEvictionPolicyInvalid(t *testing.T) {
	for _, spec := range []string{
		"", "lfu", "lru-foo", "lru:5d", "lru-downloads:180d", "weighted-lru", "weighted-lru-downloads",
		"max-age", "max-age:", "max-age-sstate:soon", "max-age:0h", "max-age:0.0d",
	} {
		if p, err := parseEvictionPolicy(spec); err == nil {
			t.Errorf("%q accepted as %+v", spec, p)
		}
	}
}
