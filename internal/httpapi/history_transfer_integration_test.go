//go:build integration

package httpapi

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/vidra/vidra-core/internal/e2ee"
)

func TestEncryptedHistoryTransfer(t *testing.T) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping Redis integration test")
	}
	opt, err := redis.ParseURL(os.Getenv("REDIS_URL"))
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	srv := videoServer(t)
	e2ee.WithHistoryRelay(rdb)(srv.e2eesvc)
	token, user := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bob, _ := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	source := registerE2EEDevice(t, srv, token, "laptop")
	target := registerE2EEDevice(t, srv, token, "phone")
	other := registerE2EEDevice(t, srv, bob, "tablet")
	key := "e2ee:history:" + user
	defer rdb.Del(t.Context(), key)
	verifier, old := strings.Repeat("a", 64), strings.Repeat("b", 64)
	cipher := strings.Repeat("A", 64)
	post := func(auth, device, proof, payload string, want int) {
		t.Helper()
		path := "/api/v1/e2ee/history-transfers"
		body := fmt.Sprintf(`{"device_id":%q,"verifier":%q`, device, proof)
		if payload == "" {
			path += "/claim"
		} else {
			body += fmt.Sprintf(`,"ciphertext":%q`, payload)
		}
		rec := sendJSONAuth(srv, "POST", path, body+"}", auth)
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: got %d, want %d and no-store", path, rec.Code, want)
		}
		var result map[string]string
		if want == 200 && (json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result) != 2 || result["source_device_id"] != source || result["ciphertext"] != cipher) {
			t.Fatal("wrong transfer content")
		}
	}
	post(token, source, strings.ToUpper(verifier), cipher, 422)
	post(token, source, verifier, "AAAA", 422)
	post(token, source, verifier, strings.Repeat("!", 64), 422)
	post(token, source, verifier, strings.Repeat("A", 4<<20+4), 422)
	post(token, other, verifier, cipher, 404)
	post(token, source, old, cipher, 204)
	post(token, source, verifier, cipher, 204)
	if ttl := rdb.TTL(t.Context(), key).Val(); ttl < 9*time.Minute || ttl > 10*time.Minute {
		t.Fatalf("unexpected TTL %s", ttl)
	}
	post(token, target, old, "", 404)
	post(token, source, verifier, "", 404)
	post(token, other, verifier, "", 404)
	post(bob, other, verifier, "", 404)
	post(token, target, verifier, "", 200)
	post(token, target, verifier, "", 404)

	post(token, source, verifier, cipher, 204)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := srv.e2eesvc.ClaimHistoryTransfer(t.Context(), uuid.MustParse(user), uuid.MustParse(target), verifier)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatal("expected exactly one successful concurrent claim")
	}
	post(token, source, verifier, cipher, 204)
	sendJSONAuth(srv, "DELETE", "/api/v1/e2ee/devices/"+source, "", token)
	post(token, target, verifier, "", 404)
}
