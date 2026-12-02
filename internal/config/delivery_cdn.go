package config

import "github.com/vidra/vidra-core/internal/cdn"

// DeliveryCDN is the edge client's configuration, in one place because more
// than one binary builds that client: the api, and the PeerTube import CLI,
// which purges for the posters it replaces and the videos it withdraws. A
// second hand-written copy of this mapping is how one of them ends up purging
// without the token header while its configuration looks identical.
func (c *Config) DeliveryCDN() cdn.Config {
	return cdn.Config{
		BaseURL:      c.DeliveryCDNBaseURL,
		PurgeURL:     c.DeliveryCDNPurgeURL,
		PurgeMethod:  c.DeliveryCDNPurgeMethod,
		PurgeHeader:  c.DeliveryCDNPurgeHeader,
		PurgeToken:   c.DeliveryCDNPurgeToken,
		PurgeTimeout: c.DeliveryCDNPurgeTimeout,
	}
}
