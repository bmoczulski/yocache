package main

import (
	"fmt"
	"strings"
)

// parseEvictionPolicy turns one --evict value into a policy that only has
// its selection fields set (kind, weighted, maxAge); the caller
// fills in the stores and other dependencies.
func parseEvictionPolicy(spec string) (*LRUPolicy, error) {
	name, arg, hasArg := strings.Cut(spec, ":")

	p := &LRUPolicy{}
	base := name
	for _, kind := range []string{"downloads", "sstate"} {
		if b, ok := strings.CutSuffix(name, "-"+kind); ok {
			base, p.kind = b, kind
		}
	}

	fail := func(why string) (*LRUPolicy, error) {
		return nil, fmt.Errorf("eviction policy %q: %s", spec, why)
	}
	switch base {
	case "lru", "weighted-lru":
		p.weighted = base == "weighted-lru"
		if p.weighted && p.kind != "sstate" {
			return fail("weighting works only for sstate, use weighted-lru-sstate")
		}
		if hasArg {
			return fail(name + " takes no value")
		}
	case "max-age":
		if arg == "" {
			return fail("needs a duration, e.g. " + name + ":180d")
		}
		age, err := parseTimeSpan(arg)
		if err != nil {
			return fail(err.Error())
		}
		if age.isZero() {
			return fail("the duration must be longer than zero")
		}
		p.maxAge = &age
	default:
		return fail("unknown policy")
	}
	return p, nil
}
