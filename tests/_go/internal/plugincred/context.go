package plugincred

import (
	"context"
	"strings"
	"testing"
)

func TestWithCarriesHeaderValueAndHost(t *testing.T) {
	ctx := With(context.Background(), "Authorization", "Bearer fixture-value", "provider.example.test:443")
	cred := From(ctx)
	if cred == nil {
		t.Fatal("From returned no credential")
	}
	if cred.Header != "Authorization" || cred.Value != "Bearer fixture-value" || cred.Host != "provider.example.test:443" {
		t.Fatalf("credential = %+v", cred)
	}
}

func TestWithRequiresEveryField(t *testing.T) {
	for _, tc := range []struct{ header, value, host string }{
		{"", "v", "h"},
		{"Authorization", "", "h"},
		{"Authorization", "v", ""},
	} {
		ctx := With(context.Background(), tc.header, tc.value, tc.host)
		if From(ctx) != nil {
			t.Fatalf("With(%q, %q, %q) attached an incomplete credential", tc.header, tc.value, tc.host)
		}
	}
}

func TestWithBoundsTheCredentialValue(t *testing.T) {
	atCap := strings.Repeat("x", MaxValueBytes)
	if cred := From(With(context.Background(), "Authorization", atCap, "h")); cred == nil || len(cred.Value) != MaxValueBytes {
		t.Fatal("a value at the cap must be retained")
	}
	overCap := strings.Repeat("x", MaxValueBytes+1)
	if cred := From(With(context.Background(), "Authorization", overCap, "h")); cred != nil {
		t.Fatalf("an over-cap value was retained: %d bytes", len(cred.Value))
	}
}

func TestFromWithoutCredential(t *testing.T) {
	if From(context.Background()) != nil {
		t.Fatal("a plain context must carry no credential")
	}
	if From(nil) != nil {
		t.Fatal("a nil context must carry no credential")
	}
	if With(nil, "Authorization", "v", "h") != nil {
		t.Fatal("With must leave a nil context nil")
	}
}
