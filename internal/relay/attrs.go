package relay

import (
	"regexp"
	"sort"
	"strings"
)

// Attrs are caller-defined attribution dimensions beyond the fixed ones
// (tenant, user, feature, module, entity): a store's location, a plan, a
// region. They are grouped by in SQL (attrs->>'location'), so they hold ids,
// not prose.
//
// On the wire: X-Usage-Attrs: location=3f2a…,plan=pro (query usage_attrs, or
// inside the path segment). On the ingest API: "attrs": {"location": "…"}.
type Attrs map[string]string

const (
	// MaxAttrs bounds the keys per call. Each key is a dashboard dimension; a
	// caller needing more is storing data, not attribution.
	MaxAttrs = 10
	// maxAttrsHeader bounds the raw header before it is parsed at all.
	maxAttrsHeader = 2048
)

var (
	attrKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	// Values are restricted to id-like characters. A ledger read by
	// dashboards is no place for free text, which is where names, e-mails
	// and prompts would end up.
	attrValue = regexp.MustCompile(`^[A-Za-z0-9._:@/-]{1,128}$`)
)

// reservedAttrs are names the fixed columns already own. Accepting them here
// would suggest that attrs.tenant could override the authenticated tenant.
var reservedAttrs = map[string]bool{
	"tenant": true, "user": true, "feature": true, "module": true,
	"entity_type": true, "entity_id": true, "session": true,
	"provider": true, "model": true,
}

// ParseAttrs reads "k=v,k=v". Pairs that fail validation are dropped and
// named in dropped; metering never fails a call over attribution.
func ParseAttrs(raw string) (attrs Attrs, dropped []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if len(raw) > maxAttrsHeader {
		return nil, []string{"(attrs longer than 2048 bytes)"}
	}
	in := Attrs{}
	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok {
			dropped = append(dropped, k)
			continue
		}
		if _, dup := in[k]; dup {
			dropped = append(dropped, k+" (repeated)")
			continue
		}
		in[k] = v
	}
	attrs, more := CleanAttrs(in)
	return attrs, append(dropped, more...)
}

// CleanAttrs validates a map from any channel and returns what may be stored,
// plus the keys it dropped and why. Keys over MaxAttrs are dropped in key
// order, so the same input always keeps the same subset.
func CleanAttrs(in map[string]string) (Attrs, []string) {
	if len(in) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var dropped []string
	out := Attrs{}
	for _, k := range keys {
		v := in[k]
		switch {
		case !attrKey.MatchString(k):
			dropped = append(dropped, quoteKey(k)+" (key must match [a-z][a-z0-9_]{0,39})")
		case reservedAttrs[k]:
			dropped = append(dropped, k+" (reserved: a fixed column)")
		case !attrValue.MatchString(v):
			dropped = append(dropped, k+" (value must be 1-128 of [A-Za-z0-9._:@/-])")
		case len(out) == MaxAttrs:
			dropped = append(dropped, k+" (over the limit of 10)")
		default:
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil, dropped
	}
	return out, dropped
}

// quoteKey keeps a bad key loggable without letting it carry a whole payload.
func quoteKey(k string) string {
	if len(k) > 40 {
		k = k[:40] + "…"
	}
	return `"` + k + `"`
}
