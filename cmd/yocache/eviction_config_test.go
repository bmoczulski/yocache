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

func TestCheckEvictionChain(t *testing.T) {
	for _, c := range []struct {
		chain string
		quota int64
		want  []string // one per expected error
	}{
		{"", 0, nil},
		{"", 1000, nil},
		{"lru", 1000, nil},
		{"max-age-downloads:180d,max-size-downloads:50%,weighted-lru-sstate", 1000, nil},
		{"weighted-lru-sstate,lru", 1000, nil},
		{"weighted-lru-sstate,lru-downloads", 1000, nil},
		{"max-age:180d,lru", 1000, nil},
		{"max-size-downloads:50%,max-age-downloads:180d", 1000, nil},
		{"lru,weighted-lru-sstate", 1000, []string{"never has"}},
		{"lru-sstate,max-size-sstate:50%", 1000, []string{"never has"}},
		{"lru-sstate,lru-downloads,lru", 1000, []string{"never has"}},
		{"weighted-lru-sstate,max-size-downloads:50%", 1000, []string{"only once"}},
		{"weighted-lru-sstate,max-age:180d", 1000, []string{"only once"}},
		{"max-size-downloads:30%", 1000, nil},
		{"max-size-downloads:70%,max-size-sstate:60%,lru", 1000, nil},
		{"max-size-downloads:100%,max-size-sstate:100%", 1000, nil},
		{"max-size-downloads:50%,max-size-sstate:50%", 1001, nil}, // half a byte each
		{"max-size-downloads:33.3%,max-size-sstate:66.7%", 1000, nil},
		{"max-size-downloads:400,max-size-sstate:60%", 1000, nil},
		{"max-size-downloads:399,max-size-sstate:60%", 1000, []string{"leave 1 B"}},
		{"max-size-downloads:30%,max-size-sstate:50%,lru", 1000, []string{"leave 200 B"}},
		{"max-size-downloads:60%,max-size-sstate:50%,max-size-downloads:40%", 1000, []string{"leave 100 B"}},
		{"max-size-downloads:300,max-size-sstate:500", 0, []string{"--quota"}},
		{"lru", 0, []string{"--quota"}},
		{"lru,lru-sstate,lru-downloads", 0, []string{"--quota", "lru-sstate never", "lru-downloads never"}},
	} {
		var ps []*LRUPolicy
		for _, spec := range strings.FieldsFunc(c.chain, func(r rune) bool { return r == ',' }) {
			p, err := parseEvictionPolicy(spec, c.quota)
			if err != nil {
				t.Fatal(err)
			}
			ps = append(ps, p)
		}
		var got []string
		if err := checkEvictionChain(ps, c.quota); err != nil {
			got = strings.Split(err.Error(), "\n")
		}
		ok := len(got) == len(c.want)
		for i := 0; ok && i < len(got); i++ {
			ok = strings.Contains(got[i], c.want[i])
		}
		if !ok {
			t.Errorf("%q, quota %d: errors %q, want %q", c.chain, c.quota, got, c.want)
		}
	}
}
