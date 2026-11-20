package config

import (
	"math"
	"reflect"
	"strconv"
	"testing"
)

// TestForceStartupBound pins the schema-driven forcing owner (M1): every
// HotReload:false field takes the boot value, every hot field keeps dst's
// value, and the copied collections never alias the boot snapshot. The
// alternate values are derived per kind, so a new boot-bound key is covered
// without a per-key patch; a new boot-bound kind fails the table loudly.
func TestForceStartupBound(t *testing.T) {
	boot := Default()
	bm := boot.Map()
	for _, f := range Schema() {
		if f.HotReload {
			continue
		}
		var alt any
		switch f.Kind {
		case KindString:
			alt = "boot-" + f.Key
		case KindBool:
			alt = !bm[f.Key].(bool)
		case KindInt:
			alt = bm[f.Key].(int) + 1
		case KindBytes:
			alt = "4KiB"
		case KindDuration:
			alt = "3h"
		case KindStrings:
			alt = []string{"boot-entry"}
		default:
			t.Fatalf("boot-bound kind %q (key %s) has no alternate in the table", f.Kind, f.Key)
		}
		if err := boot.setField(f, alt); err != nil {
			t.Fatalf("seed boot %s: %v", f.Key, err)
		}
	}
	dst := Default()
	if err := ForceStartupBound(dst, boot); err != nil {
		t.Fatal(err)
	}
	dm, want, def := dst.Map(), boot.Map(), Default().Map()
	for _, f := range Schema() {
		if f.HotReload {
			if !reflect.DeepEqual(dm[f.Key], def[f.Key]) {
				t.Errorf("hot key %s moved: %v, want the dst value %v", f.Key, dm[f.Key], def[f.Key])
			}
			continue
		}
		if !reflect.DeepEqual(dm[f.Key], want[f.Key]) {
			t.Errorf("boot-bound %s = %v, want the boot value %v", f.Key, dm[f.Key], want[f.Key])
		}
	}
	// The forced collections are copies: mutating dst never reaches boot.
	for _, f := range Schema() {
		if f.HotReload || f.Kind != KindStrings {
			continue
		}
		ds, _ := dst.fieldValue(f.Key).([]string)
		bs, _ := boot.fieldValue(f.Key).([]string)
		if len(ds) == 0 || len(bs) == 0 {
			t.Fatalf("strings key %s lost its entries in the force", f.Key)
		}
		ds[0] = "mutated"
		if bs[0] == "mutated" {
			t.Errorf("forced %s aliases the boot snapshot", f.Key)
		}
	}
	if err := ForceStartupBound(nil, boot); err == nil {
		t.Error("nil dst accepted")
	}
	if err := ForceStartupBound(dst, nil); err == nil {
		t.Error("nil boot accepted")
	}
}

// TestAsIntGuardsPlatformWidth pins the int conversion at the platform
// boundary. int is 32 bits on some supported targets; before the guard, an
// accepted int64 beyond that range wrapped and silently changed a configured
// limit. The 32-bit rejection branch only runs on a 32-bit target, while both
// widths assert the int32 boundaries stay exact and 64-bit targets keep the
// full int64 range.
func TestAsIntGuardsPlatformWidth(t *testing.T) {
	for _, value := range []int64{math.MinInt32, math.MaxInt32} {
		got, err := asInt(value)
		if err != nil {
			t.Fatalf("asInt(%d) on %d-bit int: %v", value, strconv.IntSize, err)
		}
		if int64(got) != value {
			t.Fatalf("asInt(%d) on %d-bit int = %d", value, strconv.IntSize, got)
		}
	}
	if strconv.IntSize == 32 {
		for _, value := range []int64{math.MinInt32 - 1, math.MaxInt32 + 1} {
			if got, err := asInt(value); err == nil {
				t.Fatalf("asInt(%d) on 32-bit int = %d, want a range rejection", value, got)
			}
		}
		return
	}
	for _, value := range []int64{math.MinInt32 - 1, math.MaxInt32 + 1, math.MinInt64, math.MaxInt64} {
		got, err := asInt(value)
		if err != nil {
			t.Fatalf("asInt(%d) on 64-bit int: %v", value, err)
		}
		if int64(got) != value {
			t.Fatalf("asInt(%d) on 64-bit int = %d", value, got)
		}
	}
}
