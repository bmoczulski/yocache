package main

import (
	"strings"
	"testing"
)

func TestParseEvictionPolicy(t *testing.T) {
	const quota = 1000
	for _, c := range []struct {
		spec, name, kind string
		weighted         bool
		maxAge           string
		maxSize          int64
	}{
		{spec: "lru", name: "lru"},
		{spec: "lru-sstate", name: "lru-sstate", kind: "sstate"},
		{spec: "lru-downloads", name: "lru-downloads", kind: "downloads"},
		{spec: "weighted-lru-sstate", name: "weighted-lru-sstate", kind: "sstate", weighted: true},
		{spec: "max-age:P6M", name: "max-age", maxAge: "P6M"},
		{spec: "max-age-sstate:26w", name: "max-age-sstate", kind: "sstate", maxAge: "26w"},
		{spec: "max-age-downloads:180d", name: "max-age-downloads", kind: "downloads", maxAge: "180d"},
		{spec: "max-size-sstate:0.5KiB", name: "max-size-sstate", kind: "sstate", maxSize: 512},
		{spec: "max-size-downloads:12.5%", name: "max-size-downloads", kind: "downloads", maxSize: 125},
		{spec: "max-size-downloads:33.33%", name: "max-size-downloads", kind: "downloads", maxSize: 334},
		{spec: "max-size-downloads:100%", name: "max-size-downloads", kind: "downloads", maxSize: 1000},
		{spec: "max-size-downloads:1000", name: "max-size-downloads", kind: "downloads", maxSize: 1000},
	} {
		p, err := parseEvictionPolicy(c.spec, quota)
		if err != nil {
			t.Errorf("%s: %v", c.spec, err)
			continue
		}
		age := ""
		if p.maxAge != nil {
			age = p.maxAge.String()
		}
		// Name is a metrics label, so it must not carry the value.
		if p.Name() != c.name || p.kind != c.kind || p.weighted != c.weighted || age != c.maxAge || p.maxSize != c.maxSize {
			t.Errorf("%s = %s %+v (max age %q)", c.spec, p.Name(), p, age)
		}
	}
}

func TestParseEvictionPolicyInvalid(t *testing.T) {
	for _, spec := range []string{
		"", "lfu", "lru-foo", "lru:5d", "lru-downloads:180d", "weighted-lru", "weighted-lru-downloads",
		"max-age", "max-age:", "max-age-sstate:soon", "max-age:0h", "max-age:0.0d",
		"max-size:50GiB", "max-size-downloads", "max-size-downloads:", "max-size-downloads:0",
		"max-size-downloads:0%", "max-size-downloads:101%", "max-size-downloads:NaN%", "max-size-downloads:big",
		"max-size-downloads:1001",
	} {
		if p, err := parseEvictionPolicy(spec, 1000); err == nil {
			t.Errorf("%q accepted as %+v", spec, p)
		}
	}
	if _, err := parseEvictionPolicy("max-size-downloads:50%", 0); err == nil || !strings.Contains(err.Error(), "--quota") {
		t.Errorf("percentage without a quota: err = %v, want one naming --quota", err)
	}
	if _, err := parseEvictionPolicy("max-size-downloads:50GiB", 0); err != nil {
		t.Errorf("absolute size without a quota: %v", err)
	}
}
