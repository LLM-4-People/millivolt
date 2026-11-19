package plugincred

import (
	"context"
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
