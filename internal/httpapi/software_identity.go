package httpapi

import "github.com/vidra/vidra-core/internal/version"

// softwareMachineName is the software's machine-readable name, spelled once for
// the public surfaces so that every one of them is gated (branding.SoftwareName).
const softwareMachineName = "vidra"

// What NodeInfo reports on a white-labelled instance. Its schema constrains
// software.name to ^[a-z0-9-]+$ and requires a version, and a strict peer
// rejects a document that breaks it, so these cannot simply be emptied.
const (
	whiteLabelNodeInfoSoftwareName    = "unknown"
	whiteLabelNodeInfoSoftwareVersion = "0.0.0"
)

// buildIdentity is the running build, unconditionally. Only surfaces the edge
// does not publish may use it directly: /schemaz, which host-local tooling
// dials on loopback. Everything a visitor can reach uses publicBuildIdentity.
func buildIdentity() versionResponse {
	return versionResponse{
		Name:      softwareMachineName,
		Version:   version.Version,
		Commit:    version.Commit,
		BuildDate: version.Date,
		Go:        version.GoVersion(),
	}
}

// publicBuildIdentity is what an UNAUTHENTICATED surface may say about the
// running build: everything, unless the operator white-labelled the instance
// (branding_hide_software_name), in which case nothing.
//
// The toggle used to gate rendering only, on the theory that these fields are
// protocol. No peer or client branches on them, and leaving them set made the
// toggle cosmetic: the pages stopped naming the software while GET /version
// published its name, version, commit and build date, and the frontend inlines
// GET /instance into every server-rendered page. One reader does exist: the
// release-acceptance harnesses compare the edge's /version to the release under
// test, so against a white-labelled host they must read /schemaz on loopback.
// Emptied, not dropped, so documents keep their shape.
func (s *Server) publicBuildIdentity() versionResponse {
	if s.hideSoftwareName() {
		return versionResponse{}
	}
	return buildIdentity()
}

// publicNodeInfoSoftware is publicBuildIdentity for the two NodeInfo documents.
func (s *Server) publicNodeInfoSoftware() nodeInfoSoftware {
	if s.hideSoftwareName() {
		return nodeInfoSoftware{Name: whiteLabelNodeInfoSoftwareName, Version: whiteLabelNodeInfoSoftwareVersion}
	}
	return nodeInfoSoftware{Name: softwareMachineName, Version: version.Version}
}
