package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enchang1017/avior/backend/internal/platform/oidc"
)

// HTTPIAPKeys is the third-party boundary to IAP's published key set (R1): how
// often it goes back to Google is the property under test, so Google is stood
// up as an httptest server and the clock is the test's.
func TestHTTPIAPKeysBoundsFetches(t *testing.T) {
	var fetches atomic.Int32
	release := make(chan struct{})
	block := atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		if block.Load() {
			<-release
		}
		if err := json.NewEncoder(w).Encode(oidc.JWKS{Keys: []oidc.JWK{{KeyID: "k", KeyType: "EC"}}}); err != nil {
			t.Errorf("encode key set: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	now := time.Unix(1_700_000_000, 0)
	keys := NewHTTPIAPKeys(server.URL, time.Second)
	keys.now = func() time.Time { return now }
	ctx := context.Background()
	fetch := func(force bool) {
		t.Helper()
		if _, err := keys.Keys(ctx, force); err != nil {
			t.Fatalf("Keys(force=%v): %v", force, err)
		}
	}
	expect := func(want int32, what string) {
		t.Helper()
		if got := fetches.Load(); got != want {
			t.Fatalf("%s: %d fetches, want %d", what, got, want)
		}
	}

	fetch(false)
	fetch(false)
	expect(1, "a fresh cache is reused")

	fetch(true)
	expect(2, "the first forced refresh fetches")
	fetch(true)
	expect(2, "a second forced refresh within the interval is refused a fetch")

	now = now.Add(iapForcedRefreshInterval)
	fetch(true)
	expect(3, "a forced refresh after the interval fetches")

	now = now.Add(googleCacheTTL)
	fetch(false)
	expect(4, "an expired cache is fetched again")

	// Concurrent callers of an expired cache share one fetch.
	now = now.Add(googleCacheTTL)
	block.Store(true)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := keys.Keys(ctx, false); err != nil {
				t.Errorf("concurrent Keys: %v", err)
			}
		}()
	}
	for fetches.Load() < 5 {
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	expect(5, "concurrent callers share one fetch")
}
