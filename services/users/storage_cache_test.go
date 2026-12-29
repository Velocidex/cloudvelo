package users

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Velocidex/ttlcache/v2"
	opensearch "github.com/opensearch-project/opensearch-go/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"www.velocidex.com/golang/cloudvelo/config"
	cvelo_services "www.velocidex.com/golang/cloudvelo/services"
	api_proto "www.velocidex.com/golang/velociraptor/api/proto"
	config_proto "www.velocidex.com/golang/velociraptor/config/proto"
	"www.velocidex.com/golang/velociraptor/services"
	"www.velocidex.com/golang/velociraptor/services/orgs"
)

func TestUserStorageLRUCacheWrapsCachedUserObject(t *testing.T) {
	var getCalls atomic.Int32
	var stored atomic.Value

	initial := &api_proto.VelociraptorUser{Name: "alice"}
	initialJSON, err := protojson.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	stored.Store(UserRecord{Username: "alice", Record: string(initialJSON), DocType: "users"})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			getCalls.Add(1)
			rec := stored.Load().(UserRecord)
			_ = json.NewEncoder(w).Encode(map[string]any{"_source": rec})
		case http.MethodPut, http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			var rec UserRecord
			if err := json.Unmarshal(body, &rec); err == nil && rec.Username != "" {
				stored.Store(rec)
			}
			_, _ = w.Write([]byte(`{"result":"updated"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	osClient, err := opensearch.NewClient(opensearch.Config{Addresses: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	cvelo_services.SetElasticClient(cvelo_services.PrimaryOpenSearch, osClient)
	defer cvelo_services.SetElasticClient(cvelo_services.PrimaryOpenSearch, nil)

	// Register a minimal org manager so GetUserWithHashes succeeds past line 94.
	var wg sync.WaitGroup
	if _, err := services.GetOrgManager(); err != nil {
		om, err := orgs.NewOrgManager(context.Background(), &wg, &config_proto.Config{})
		if err != nil {
			t.Fatal(err)
		}
		services.RegisterOrgManager(om)
	}

	cache := ttlcache.NewCache()
	cache.SetTTL(time.Minute)
	mgr := &UserStorageManager{
		config_obj: &config.Config{},
		lru:        cache,
	}

	ctx := context.Background()
	u1, err := mgr.GetUserWithHashes(ctx, "alice")
	if err != nil {
		t.Fatalf("first GetUserWithHashes failed: %v", err)
	}
	if u1.Name != "alice" {
		t.Fatalf("got user %q, want alice", u1.Name)
	}
	if got := getCalls.Load(); got != 1 {
		t.Fatalf("expected 1 backend GET after first fetch, got %d", got)
	}

	// Second fetch must be served from LRU cache as *_CachedUserObject.
	u2, err := mgr.GetUserWithHashes(ctx, "alice")
	if err != nil {
		t.Fatalf("second GetUserWithHashes failed: %v", err)
	}
	if u2.Name != "alice" {
		t.Fatalf("got user %q, want alice", u2.Name)
	}
	if got := getCalls.Load(); got != 1 {
		t.Fatalf("expected second GetUserWithHashes to hit LRU cache (1 GET total), got %d", got)
	}

	// Updating via SetUser must refresh the cached *_CachedUserObject after persistence.
	updated := &api_proto.VelociraptorUser{Name: "alice", Email: "alice@example.com"}
	if err := mgr.SetUser(ctx, updated); err != nil {
		t.Fatalf("SetUser failed: %v", err)
	}
	u3, err := mgr.GetUserWithHashes(ctx, "alice")
	if err != nil {
		t.Fatalf("third GetUserWithHashes failed: %v", err)
	}
	if u3.Email != "alice@example.com" {
		t.Fatalf("expected cached email alice@example.com after SetUser, got %q", u3.Email)
	}
	if got := getCalls.Load(); got != 1 {
		t.Fatalf("expected GetUserWithHashes after SetUser to hit cache (1 GET total), got %d", got)
	}
}
