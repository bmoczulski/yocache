package main

import "testing"

func TestParseEvictionPolicy(t *testing.T) {
	for _, c := range []struct {
		spec, name, kind string
		weighted         bool
	}{
		{spec: "lru", name: "lru"},
		{spec: "lru-sstate", name: "lru-sstate", kind: "sstate"},
		{spec: "lru-downloads", name: "lru-downloads", kind: "downloads"},
		{spec: "weighted-lru-sstate", name: "weighted-lru-sstate", kind: "sstate", weighted: true},
	} {
		p, err := parseEvictionPolicy(c.spec)
		if err != nil {
			t.Errorf("%s: %v", c.spec, err)
			continue
		}
		if p.Name() != c.name || p.kind != c.kind || p.weighted != c.weighted {
			t.Errorf("%s = %s %+v", c.spec, p.Name(), p)
		}
	}
}

func TestParseEvictionPolicyInvalid(t *testing.T) {
	for _, spec := range []string{
		"", "lfu", "lru-foo", "lru:5d", "lru-downloads:180d", "weighted-lru", "weighted-lru-downloads",
	} {
		if p, err := parseEvictionPolicy(spec); err == nil {
			t.Errorf("%q accepted as %+v", spec, p)
		}
	}
}
