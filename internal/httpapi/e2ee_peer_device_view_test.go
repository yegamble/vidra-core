package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

// What someone else may learn about a person's devices is what encrypting to
// them needs: ids and public keys. What a device is called and when it was
// last active are its owner's to see, and stay on the owner's own listing.
func TestPeerDeviceListingCarriesKeysOnly(t *testing.T) {
	srv := videoServer(t)
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	registerE2EEDevice(t, srv, adaTok, "ada-laptop")
	bobDev := registerE2EEDevice(t, srv, bobTok, "bob-phone")
	if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", `{"recipient_id":"`+bobID+`","encrypted":true}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("start encrypted = %d; body=%s", rec.Code, rec.Body.String())
	}
	devices := func(path, token string) []map[string]any {
		t.Helper()
		rec := getWithAuth(srv, path, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d; body=%s", path, rec.Code, rec.Body.String())
		}
		var out struct {
			Devices []map[string]any `json:"devices"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out.Devices
	}

	// Seen by ada, and by bob through the same route: the route decides, not who asks.
	for who, token := range map[string]string{"a peer": adaTok, "the owner, by the peer route": bobTok} {
		got := devices("/api/v1/users/"+bobID+"/e2ee/devices", token)
		if len(got) != 1 {
			t.Fatalf("%s sees %d devices, want 1", who, len(got))
		}
		d := got[0]
		for _, key := range []string{"id", "user_id", "identity_key", "signing_key", "created_at"} {
			if v, _ := d[key].(string); v == "" {
				t.Errorf("%s: %q is missing; encrypting to the device needs it", who, key)
			}
		}
		for _, key := range []string{"device_name", "last_seen_at"} {
			if _, present := d[key]; present {
				t.Errorf("%s: the listing carries %q", who, key)
			}
		}
		if d["id"] != bobDev {
			t.Errorf("%s: device id = %v, want %s", who, d["id"], bobDev)
		}
	}
	// The owner's own listing still names the device and says when it was active.
	own := devices("/api/v1/e2ee/devices", bobTok)
	if len(own) != 1 || own[0]["device_name"] != "bob-phone" || own[0]["last_seen_at"] == nil {
		t.Fatalf("own listing = %+v, want bob-phone with last_seen_at", own)
	}
}
