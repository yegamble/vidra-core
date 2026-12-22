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

func historyRelayServer(t *testing.T) (*Server, *redis.Client) {
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set; skipping Redis integration test")
	}
	opt, err := redis.ParseURL(os.Getenv("REDIS_URL"))
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	srv := videoServer(t)
	e2ee.WithHistoryRelay(rdb)(srv.e2eesvc)
	return srv, rdb
}

func TestEncryptedHistoryTransfer(t *testing.T) {
	srv, rdb := historyRelayServer(t)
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

func TestHistorySync(t *testing.T) {
	srv, rdb := historyRelayServer(t)
	token, user := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bob, _ := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	source := registerE2EEDevice(t, srv, token, "laptop")
	target := registerE2EEDevice(t, srv, token, "phone")
	other := registerE2EEDevice(t, srv, bob, "tablet")
	key := "e2ee:sync:" + user
	defer rdb.Del(t.Context(), key)
	post := func(auth, id, request, to, ciphertext string, want int) e2ee.HistorySyncResponse {
		t.Helper()
		fields := map[string]string{"device_id": id}
		for name, value := range map[string]string{"request": request, "target_device_id": to, "ciphertext": ciphertext} {
			if value != "" {
				fields[name] = value
			}
		}
		body, _ := json.Marshal(fields)
		rec := sendJSONAuth(srv, "POST", "/api/v1/e2ee/history-sync", string(body), auth)
		var out e2ee.HistorySyncResponse
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" ||
			(want == 200 && (json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Pending == nil)) {
			t.Fatalf("history sync: got %d, want %d with valid no-store response", rec.Code, want)
		}
		return out
	}
	post(token, source, "request", target, "", 422)
	post(token, source, "request", source, "sealed", 422)
	post(token, source, "request", other, "sealed", 404)
	post(token, other, "request", "", "", 404)
	post(token, source, strings.Repeat("ø", 1025), "", "", 422)
	post(token, source, "request", target, strings.Repeat("a", 4202497), 422)
	post(token, target, "old", "", "", 200)
	if len(post(token, target, "new", "", "", 200).Pending) != 0 || len(post(bob, other, "", "", "", 200).Pending) != 0 {
		t.Fatal("self or unrelated account saw a pending request")
	}
	pending := post(token, source, "", "", "", 200).Pending
	if len(pending) != 1 || pending[0].DeviceID != target || pending[0].Request != "new" {
		t.Fatal("missing latest request")
	}
	post(token, source, "old", target, "stale", 409)
	post(token, source, "new", target, "sealed", 200)
	post(token, source, "new", target, "duplicate", 409)
	if post(token, target, "", "", "", 200).Delivery != nil || post(token, target, "other", "", "", 200).Delivery != nil {
		t.Fatal("unmatched poll consumed reply")
	}
	reply := post(token, target, "new", "", "", 200).Delivery
	if reply == nil || reply.DeviceID != source || reply.Request != "new" || reply.Ciphertext != "sealed" {
		t.Fatal("wrong delivery")
	}
	if post(token, target, "new", "", "", 200).Delivery != nil {
		t.Fatal("delivery replayed")
	}
	post(token, source, "new", target, "duplicate", 409)
	post(token, target, "expired", "", "", 200)
	rdb.HSet(t.Context(), key, "ttl:"+target, 0)
	post(token, source, "expired", target, "sealed", 409)
	post(token, target, "next", "", "", 200)
	dst, request, body := uuid.MustParse(target), "next", "sealed"
	in := e2ee.HistorySyncRequest{DeviceID: uuid.MustParse(source), Target: &dst, Request: &request, Ciphertext: &body}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := srv.e2eesvc.SyncHistory(t.Context(), uuid.MustParse(user), in)
			results <- err
		}()
	}
	a, b := <-results, <-results
	if !(a == nil && b == e2ee.ErrSyncConflict || b == nil && a == e2ee.ErrSyncConflict) {
		t.Fatal("expected one successful response and one stale response")
	}
	if ttl := rdb.TTL(t.Context(), key).Val(); ttl <= 0 || ttl > 2*time.Minute {
		t.Fatalf("unexpected TTL %s", ttl)
	}
	sendJSONAuth(srv, "DELETE", "/api/v1/e2ee/devices/"+source, "", token)
	if post(token, target, "next", "", "", 200).Delivery != nil {
		t.Fatal("removed device still delivered")
	}
}
