package config

import (
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/cdn"
)

// Two binaries purge the same edge. If one of them drops a field — the token
// header, say — its purges are refused while the other's succeed, and nothing
// about either configuration looks wrong.
func TestDeliveryCDNCarriesEveryPurgeSetting(t *testing.T) {
	c := &Config{
		DeliveryCDNBaseURL:      "https://cdn.example.com",
		DeliveryCDNPurgeURL:     "https://purge.example.com/{path}",
		DeliveryCDNPurgeMethod:  "PURGE",
		DeliveryCDNPurgeHeader:  "X-Purge-Token",
		DeliveryCDNPurgeToken:   "t",
		DeliveryCDNPurgeTimeout: 7 * time.Second,
	}
	want := cdn.Config{
		BaseURL: "https://cdn.example.com", PurgeURL: "https://purge.example.com/{path}",
		PurgeMethod: "PURGE", PurgeHeader: "X-Purge-Token", PurgeToken: "t", PurgeTimeout: 7 * time.Second,
	}
	if got := c.DeliveryCDN(); got != want {
		t.Errorf("DeliveryCDN() = %+v, want %+v", got, want)
	}
}
