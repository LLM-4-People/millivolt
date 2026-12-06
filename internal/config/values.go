package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// PayloadMemo is the one-entry cache for one live config's exported payload.
// Map() walks the whole schema through reflection on every call, so the payload
// is built once per live *Config and shared after that (see pointerMemo for the
// invalidation contract).
type PayloadMemo struct{ pointerMemo[map[string]any] }

// Map returns the exported payload for cfg, computing it at most once per
// distinct *Config. The result is SHARED with every caller until the live
// config pointer changes and must be treated as immutable: encode it, never
// mutate the map or a value inside it. Concurrent first callers serialize on
// the one computation (a bootstrap burst per tab, not a hot path) and then
// reuse the stored payload.
func (m *PayloadMemo) Map(cfg *Config) map[string]any {
	// Clone first, exactly like the pre-memo bootstrap did: the payload is
	// shared beyond this call, so it must not alias the live snapshot.
	return m.get(cfg, func(c *Config) map[string]any { return c.Clone().Map() })
}

// Map exports every schema field as a JSON-friendly value: durations are Go
// duration strings ("5s", "2m") and byte sizes are magnitude-plus-unit strings
// ("32MiB", "4KiB"), never nanoseconds or raw byte counts. This is what GET
// /admin/config returns and what the dashboard round-trips through POST.
func (c *Config) Map() map[string]any {
	out := make(map[string]any, len(Schema()))
	for _, f := range Schema() {
		out[f.Key] = exportValue(f, c.fieldValue(f.Key))
	}
	return out
}

// Apply overlays values onto c. Unknown keys are rejected (deny by default).
// Types are coerced from JSON (float64 integers, duration strings). Call
// Validate after Apply; this only does per-field type conversion.
func (c *Config) Apply(values map[string]any) error {
	if values == nil {
		return fmt.Errorf("values is required")
	}
	// Config_get redacts credential-class provider headers to RedactionMarker
	// before the document reaches a model. Posting that document back unchanged
	// must keep the loaded secrets, not install the marker as the value. The
	// pre-apply maps stay valid: setField replaces the whole Providers field.
	previousHeaders := make(map[string]map[string]string, len(c.Providers))
	for label, provider := range c.Providers {
		previousHeaders[label] = provider.Headers
	}
	for k, v := range values {
		f := FieldByKey(k)
		if f == nil {
			return errUnknownKey(k)
		}
		if f.Category == "storm" && v == nil {
			return fmt.Errorf("%s: null is not a valid setting", k)
		}
		if err := c.setField(*f, v); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		if f.Kind == KindProviders {
			c.restoreRedactedProviderHeaders(previousHeaders)
		}
	}
	return nil
}

// restoreRedactedProviderHeaders replaces a marker header with the value the
// pre-apply config held for the same provider label and header name. A marker
// with no prior value stays as-is: the operator sees that a secret is missing
// rather than a silently empty header. A genuinely new value is untouched.
func (c *Config) restoreRedactedProviderHeaders(previous map[string]map[string]string) {
	for label, provider := range c.Providers {
		for name, value := range provider.Headers {
			if value != RedactionMarker {
				continue
			}
			if prior, ok := previous[label][name]; ok {
				provider.Headers[name] = prior
			}
		}
	}
}

// StartupBoundChanges returns yaml keys that differ between cur and next and
// cannot hot-reload. Driven by Schema().HotReload - the same flag the
// Settings UI uses to badge "restart".
func StartupBoundChanges(cur, next *Config) []string {
	if cur == nil || next == nil {
		return nil
	}
	cm, nm := cur.Map(), next.Map()
	var out []string
	for _, f := range Schema() {
		if f.HotReload {
			continue
		}
		if !reflect.DeepEqual(cm[f.Key], nm[f.Key]) {
			out = append(out, f.Key)
		}
	}
	return out
}

// ForceStartupBound copies every boot-bound (HotReload:false) schema field
// from boot onto dst, so a reload publishes exactly the values the live
// process runs: the runtime, routes and storage keep their boot shape, and
// the effective document must not report a persisted change as applied.
// Schema().HotReload is the one classification owner shared with
// StartupBoundChanges and the Settings restart badge, so a new boot-bound
// key is forced here without a per-key patch (M1). Values cross the same
// export owner Map uses, so copied collections never alias the boot snapshot.
func ForceStartupBound(dst, boot *Config) error {
	if dst == nil || boot == nil {
		return fmt.Errorf("config is required")
	}
	for _, f := range Schema() {
		if f.HotReload {
			continue
		}
		if err := dst.setField(f, exportValue(f, boot.fieldValue(f.Key))); err != nil {
			return fmt.Errorf("%s: %w", f.Key, err)
		}
	}
	return nil
}

// DiffKeys returns Schema keys whose exported values differ between a and b.
func DiffKeys(a, b *Config) []string {
	if a == nil || b == nil {
		return nil
	}
	am, bm := a.Map(), b.Map()
	var out []string
	for _, f := range Schema() {
		if !reflect.DeepEqual(am[f.Key], bm[f.Key]) {
			out = append(out, f.Key)
		}
	}
	return out
}

// OverlayNonDefault copies src keys that differ from Default() onto dst.
// Keys still at the built-in default are left untouched on dst.
func OverlayNonDefault(dst, src *Config) error {
	if dst == nil || src == nil {
		return fmt.Errorf("config is required")
	}
	keys := DiffKeys(src, Default())
	if len(keys) == 0 {
		return nil
	}
	sm := src.Map()
	overlay := make(map[string]any, len(keys))
	for _, k := range keys {
		overlay[k] = sm[k]
	}
	return dst.Apply(overlay)
}

// FormatDuration renders a duration the way proxy.yaml writes it: 0s, 500ms,
// 5s, 2m, 3h. Coarsest exact unit wins so generated YAML stays readable.
func FormatDuration(d time.Duration) string {
	if d == 0 {
		return "0s"
	}
	// Duration.String handles math.MinInt64 without negating it, so the
	// fallback below never sees the one value whose magnitude overflows int64.
	if d == time.Duration(math.MinInt64) {
		return d.String()
	}
	neg := d < 0
	if neg {
		d = -d
	}
	var s string
	switch {
	case d%time.Hour == 0:
		s = fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		s = fmt.Sprintf("%dm", d/time.Minute)
	case d%time.Second == 0:
		s = fmt.Sprintf("%ds", d/time.Second)
	case d%time.Millisecond == 0:
		s = fmt.Sprintf("%dms", d/time.Millisecond)
	case d%time.Microsecond == 0:
		s = fmt.Sprintf("%dus", d/time.Microsecond)
	default:
		s = d.String()
	}
	if neg {
		return "-" + s
	}
	return s
}

func exportValue(f Field, v any) any {
	switch f.Kind {
	case KindDuration:
		if d, ok := v.(time.Duration); ok {
			return FormatDuration(d)
		}
		return FormatDuration(0)
	case KindBytes:
		if s, ok := byteValueString(v); ok {
			return s
		}
		return FormatByteSize(0)
	case KindStrings:
		ss, _ := v.([]string)
		out := make([]string, len(ss))
		copy(out, ss)
		return out
	case KindProviders:
		m, ok := v.(map[string]ProviderOverride)
		if !ok || m == nil {
			return map[string]ProviderOverride{}
		}
		out := make(map[string]ProviderOverride, len(m))
		for k, pv := range m {
			nv := ProviderOverride{
				CostKeys:    append([]string(nil), pv.CostKeys...),
				UsageKeys:   cloneStrMap(pv.UsageKeys),
				ModelsPath:  pv.ModelsPath,
				ModelsKeys:  cloneStrMap(pv.ModelsKeys),
				EnsureTools: append([]string(nil), pv.EnsureTools...),
				Headers:     cloneStrMap(pv.Headers),
			}
			out[k] = nv
		}
		return out
	case KindAliases:
		m, ok := v.(map[string]string)
		if !ok || m == nil {
			return map[string]string{}
		}
		out := make(map[string]string, len(m))
		for k, pv := range m {
			out[k] = pv
		}
		return out
	case KindRequestOverrides:
		rs, ok := v.([]RequestOverride)
		if !ok || rs == nil {
			return []RequestOverride{}
		}
		return cloneRequestOverrides(rs)
	case KindSubConversations:
		ss, ok := v.([]SubConversation)
		if !ok || ss == nil {
			return []SubConversation{}
		}
		return cloneSubConversations(ss)
	default:
		return v
	}
}

func (c *Config) fieldValue(key string) any {
	rv := c.fieldRV(key)
	if !rv.IsValid() {
		return nil
	}
	return rv.Interface()
}

func (c *Config) fieldRV(key string) reflect.Value {
	v := reflect.ValueOf(c).Elem()
	if key == "upstream_timeout" {
		return v.FieldByName("UpstreamTimeout")
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := strings.Split(t.Field(i).Tag.Get("yaml"), ",")[0]
		if tag == key {
			return v.Field(i)
		}
	}
	return reflect.Value{}
}

func (c *Config) setField(f Field, v any) error {
	rv := c.fieldRV(f.Key)
	if !rv.IsValid() || !rv.CanSet() {
		return fmt.Errorf("internal: no settable field for %q", f.Key)
	}
	switch f.Kind {
	case KindString:
		s, err := asString(v)
		if err != nil {
			return err
		}
		rv.SetString(s)
	case KindInt:
		n, err := asInt(v)
		if err != nil {
			return err
		}
		rv.SetInt(int64(n))
	case KindBytes:
		n, err := parseByteSize(v)
		if err != nil {
			return err
		}
		rv.SetInt(n)
	case KindBool:
		b, err := asBool(v)
		if err != nil {
			return err
		}
		rv.SetBool(b)
	case KindDuration:
		d, err := asDuration(v)
		if err != nil {
			return err
		}
		rv.SetInt(int64(d))
	case KindStrings:
		ss, err := asStrings(v)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(ss))
	case KindProviders:
		p, err := asProviders(v)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(p))
	case KindAliases:
		a, err := asAliases(v)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(a))
	case KindModelRules:
		rs, err := asModelRules(v)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(rs))
	case KindRequestOverrides:
		ro, err := asRequestOverrides(v)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(ro))
	case KindSubConversations:
		sc, err := asSubConversations(v)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(sc))
	default:
		return fmt.Errorf("unsupported kind %q", f.Kind)
	}
	return nil
}

func asString(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case nil:
		return "", nil
	default:
		return "", fmt.Errorf("want string, got %T", v)
	}
}

func asBool(v any) (bool, error) {
	switch t := v.(type) {
	case bool:
		return t, nil
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(t))
		if err != nil {
			return false, fmt.Errorf("want bool")
		}
		return b, nil
	default:
		return false, fmt.Errorf("want bool, got %T", v)
	}
}

func asInt(v any) (int, error) {
	n, err := asInt64(v)
	if err != nil {
		return 0, err
	}
	// int is 32 bits on some supported targets; reject a value that would wrap
	// instead of silently changing the configured limit. math.MinInt and
	// math.MaxInt make the bound explicit on every target, so the conversion
	// is safe even where the 32-bit branch is compiled out.
	if n < math.MinInt || n > math.MaxInt {
		return 0, fmt.Errorf("want integer in [%d, %d], got %d", math.MinInt, math.MaxInt, n)
	}
	return int(n), nil
}

func asInt64(v any) (int64, error) {
	switch t := v.(type) {
	case int:
		return int64(t), nil
	case int64:
		return t, nil
	case float64:
		n := int64(t)
		if float64(n) != t {
			return 0, fmt.Errorf("want integer, got %v", t)
		}
		return n, nil
	case json.Number:
		return t.Int64()
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, fmt.Errorf("want integer")
		}
		return strconv.ParseInt(s, 10, 64)
	default:
		return 0, fmt.Errorf("want integer, got %T", v)
	}
}

func asDuration(v any) (time.Duration, error) {
	switch t := v.(type) {
	case time.Duration:
		return t, nil
	case string:
		s := strings.TrimSpace(t)
		// Settings text fields may submit a typed 0; YAML overlay still requires 0s.
		if s == "" || s == "0" || s == FormatDuration(0) {
			return 0, nil
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("want duration (e.g. %s, %s, %s, %s)",
				FormatDuration(500*time.Millisecond), FormatDuration(5*time.Second),
				FormatDuration(2*time.Minute), FormatDuration(time.Hour))
		}
		return d, nil
	default:
		return 0, fmt.Errorf("want duration string, got %T", v)
	}
}

func asStrings(v any) ([]string, error) {
	if v == nil {
		return []string{}, nil
	}
	switch t := v.(type) {
	case []string:
		// Explicit list entries must reach Validate unchanged. Dropping an
		// empty allowlist entry can turn malformed input into unrestricted access.
		return append([]string{}, t...), nil
	case []any:
		out := make([]string, 0, len(t))
		for i, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("item %d: want string, got %T", i, item)
			}
			out = append(out, s)
		}
		return out, nil
	case string:
		var out []string
		for _, line := range strings.Split(t, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				out = append(out, line)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("want list of string, got %T", v)
	}
}

// strictCoerce owns the Settings-POST coercion skeleton shared by the
// map/list settings decoders: nil stays nil (the field is absent - no
// change), an already-typed value passes through verbatim (a typed nil map
// stays nil - "no change"), and anything else is re-marshaled and strictly
// decoded with DisallowUnknownFields so a drifted or hostile POST shape can
// never smuggle unknown fields past the schema. A re-marshaled null or
// empty collection returns the caller's empty collection - an explicit
// clear, not an absent field. Callers keep their per-entry validation and
// error vocabulary.
func strictCoerce[T any](v any, empty T, emptyLiteral, want, shape string) (T, error) {
	if v == nil {
		var zero T
		return zero, nil
	}
	if t, ok := v.(T); ok {
		return t, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		var zero T
		return zero, errors.New(want)
	}
	if string(b) == "null" || string(b) == emptyLiteral {
		return empty, nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var out T
	if err := dec.Decode(&out); err != nil {
		var zero T
		return zero, fmt.Errorf("%s: %w", shape, err)
	}
	return out, nil
}

func asProviders(v any) (map[string]ProviderOverride, error) {
	m, err := strictCoerce(v, map[string]ProviderOverride{}, "{}", "want object",
		"want {label: {cost_keys, usage_keys, models_path, models_keys, ensure_tools, headers}}")
	if err != nil {
		return nil, err
	}
	for label := range m {
		if strings.TrimSpace(label) == "" {
			return nil, fmt.Errorf("provider label must be non-empty")
		}
	}
	return m, nil
}

// asModelRules coerces the Settings POST shape of model_rules (ordered
// list of {mode, from, to}). Field-level shape is checked here so a
// malformed rule fails the Apply with a clear error; semantic validation
// (mode vocabulary, pattern compilability, cap) runs in Validate - the same
// gate the YAML path passes through.
func asModelRules(v any) ([]ModelRule, error) {
	return strictCoerce(v, []ModelRule{}, "[]", "want list", "want [{mode, from, to}]")
}

// asRequestOverrides coerces the Settings POST shape of request_overrides
// (ordered list of {client, provider, model, headers, remove_headers,
// body}). Field-level shape is checked here so a malformed rule fails the
// Apply with a clear error; semantic validation (scope, header grammar and
// ownership, body band, cap) runs in Validate - the same gate the YAML path
// passes through.
func asRequestOverrides(v any) ([]RequestOverride, error) {
	return strictCoerce(v, []RequestOverride{}, "[]", "want list",
		"want [{client, provider, model, headers, remove_headers, body}]")
}

// asSubConversations coerces the Settings POST shape of sub_conversations
// (ordered list of {client, params, strip}). Field-level shape is checked
// here so a malformed entry fails the Apply with a clear error; semantic
// validation (client required, params grammar, caps, duplicate clients)
// runs in Validate - the same gate the YAML path passes through.
func asSubConversations(v any) ([]SubConversation, error) {
	return strictCoerce(v, []SubConversation{}, "[]", "want list",
		"want [{client, params, strip}]")
}

// asAliases coerces the JSON shape of provider_aliases (map of old label →
// canonical label). It delegates to the shared normalizer, so both sides are
// trimmed and lowercased before the Settings POST reaches WriteFile; an empty
// or colliding pair fails the Apply with a clear error instead of silently
// splitting the label again.
func asAliases(v any) (map[string]string, error) {
	m, err := strictCoerce(v, map[string]string{}, "{}", "want object",
		"want {old label: canonical label}")
	if err != nil {
		return nil, err
	}
	return normalizeProviderAliases(m)
}
