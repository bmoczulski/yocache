package main

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/dustin/go-humanize"
)

// parseEvictionPolicy turns one --evict value into a policy that only has
// its selection fields set (kind, weighted, maxAge, maxSize); the caller
// fills in the stores and other dependencies. quota is the total storage
// quota in bytes, 0 if unlimited, which a percentage refers to.
func parseEvictionPolicy(spec string, quota int64) (*LRUPolicy, error) {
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
	case "max-size":
		if p.kind == "" {
			return fail("use max-size-sstate or max-size-downloads; --quota limits the total")
		}
		if arg == "" {
			return fail("needs a size or a share of the quota, e.g. " + name + ":50GiB or " + name + ":50%")
		}
		size, err := parseMaxSize(arg, quota)
		if err != nil {
			return fail(err.Error())
		}
		p.maxSize = size
	default:
		return fail("unknown policy")
	}
	return p, nil
}

// parseMaxSize parses "50GiB", or "50%" as a share of quota. A share is
// rounded up, so that shares adding up to 100% cover the whole quota.
func parseMaxSize(s string, quota int64) (int64, error) {
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		v, err := strconv.ParseFloat(pct, 64)
		if err != nil || !(v > 0 && v <= 100) {
			return 0, fmt.Errorf("invalid percentage %q: want more than 0%% and at most 100%%", s)
		}
		if quota <= 0 {
			return 0, fmt.Errorf("a percentage needs --quota to be set")
		}
		return min(int64(math.Ceil(float64(quota)*v/100)), quota), nil
	}
	v, err := humanize.ParseBytes(s)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %v", s, err)
	}
	if v == 0 || v > math.MaxInt64 {
		return 0, fmt.Errorf("invalid size %q: out of range", s)
	}
	if quota > 0 && int64(v) > quota {
		return 0, fmt.Errorf("the limit is above --quota (%s)", humanize.IBytes(uint64(quota)))
	}
	return int64(v), nil
}

// maxSizeLimits returns each kind's max-size limit, kind → bytes, for the
// kinds that have one. With several for one kind the lowest is the one that
// holds, as every policy of the chain may run.
func maxSizeLimits(policies []*LRUPolicy) map[string]int64 {
	limits := map[string]int64{}
	for _, p := range policies {
		if l, ok := limits[p.kind]; p.maxSize > 0 && (!ok || p.maxSize < l) {
			limits[p.kind] = p.maxSize
		}
	}
	return limits
}

// checkEvictionChain refuses policies that can't do what they are there for.
// A policy runs only when the ones before it couldn't free enough, so after
// an lru or weighted-lru, which goes on until its kind is empty, nothing of
// that kind is left for a later one. The error lists every problem, one per
// line.
func checkEvictionChain(policies []*LRUPolicy, quota int64) error {
	if len(policies) == 0 {
		return nil
	}
	var errs []error
	if quota == 0 {
		errs = append(errs, errors.New("nothing is ever evicted without --quota: set one, or remove --evict"))
	}
	// A single limit leaves the other kind unrestricted, so only two of them
	// can keep part of the quota from being used.
	limits := maxSizeLimits(policies)
	// quota-dl > ss rather than dl+ss < quota, which could overflow.
	if dl, ss := limits["downloads"], limits["sstate"]; dl > 0 && ss > 0 && quota-dl > ss {
		errs = append(errs, fmt.Errorf("max-size-downloads and max-size-sstate leave %s of --quota unused: raise one, or remove one",
			humanize.IBytes(uint64(quota-dl-ss))))
	}
	drained := map[string]string{} // kind → first policy that empties it
	for _, p := range policies {
		kinds := []string{p.kind}
		if p.kind == "" {
			kinds = []string{"downloads", "sstate"}
		}
		limited := p.maxAge != nil || p.maxSize > 0

		reachable := false
		for _, k := range kinds {
			if drained[k] == "" {
				reachable = true
			}
		}
		switch {
		case !reachable:
			errs = append(errs, fmt.Errorf("%s never has anything to evict: %s before it covers the same artifacts",
				p.Name(), drained[kinds[0]]))
		case limited:
			for _, k := range []string{"downloads", "sstate"} {
				if by := drained[k]; by != "" {
					errs = append(errs, fmt.Errorf("%s would run only once %s has evicted all %s: put %s first",
						p.Name(), by, k, p.Name()))
				}
			}
		}
		if !limited {
			for _, k := range kinds {
				if drained[k] == "" {
					drained[k] = p.Name()
				}
			}
		}
	}
	return errors.Join(errs...)
}
