package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// An encrypted send addressed only to the sender's own devices delivers
// nothing to the other participant, so it is refused (422) rather than stored.
func TestE2EESendMustReachTheOtherParticipant(t *testing.T) {
	srv := videoServer(t)
	adaTok, _ := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	laptop := registerE2EEDevice(t, srv, adaTok, "ada-laptop")
	phone := registerE2EEDevice(t, srv, adaTok, "ada-phone")
	bobDev := registerE2EEDevice(t, srv, bobTok, "bob-phone")

	var enc conversationView
	_ = json.Unmarshal(sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", `{"recipient_id":"`+bobID+`","encrypted":true}`, adaTok).Body.Bytes(), &enc)
	path := "/api/v1/conversations/" + enc.ID + "/messages"

	selfOnly := fmt.Sprintf(`{"sender_device_id":%q,"envelopes":[{"recipient_device_id":%q,"message_type":1,"ciphertext":"zzz"}]}`, laptop, phone)
	if rec := sendJSONAuth(srv, http.MethodPost, path, selfOnly, adaTok); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("send to own devices only = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	fanOut := fmt.Sprintf(`{"sender_device_id":%q,"envelopes":[{"recipient_device_id":%q,"message_type":1,"ciphertext":"zzz"},{"recipient_device_id":%q,"message_type":1,"ciphertext":"zzz"}]}`, laptop, phone, bobDev)
	if rec := sendJSONAuth(srv, http.MethodPost, path, fanOut, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("fan-out send = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
}
