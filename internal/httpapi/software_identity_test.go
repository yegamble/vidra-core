package httpapi

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/federation"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/version"
)

// softwareIdentityServer mounts the federation routes over a settings overlay,
// so every surface that describes the build can be read in both states of
// branding_hide_software_name.
func softwareIdentityServer(t *testing.T, hidden bool) *Server {
	t.Helper()
	cfg := fedTestConfig()
	// The instance's own name is published on every one of these surfaces, so
	// it must not contain the software's name or "absent" proves nothing.
	cfg.InstanceName = "ExampleTube"
	settingssvc := instancesettings.NewService(newInstanceSettingsFakeRepo(), settingsDefaultsFromConfig(cfg))
	if err := settingssvc.Load(context.Background()); err != nil {
		t.Fatalf("settings load: %v", err)
	}
	if hidden {
		if err := settingssvc.Apply(context.Background(), map[string]instancesettings.Update{
			instancesettings.KeyBrandingHideSoftwareName: {Value: "true"},
		}, uuid.New()); err != nil {
			t.Fatalf("hide the software name: %v", err)
		}
	}
	fedsvc := federation.NewService(newFedRepoFor(cfg), federation.WithBaseURL(cfg.PublicBaseURL))
	return New(cfg, nil, nil, WithFederationService(fedsvc), WithSettingsService(settingssvc))
}

// softwareBlock reads the software object every one of these documents carries.
func softwareBlock(t *testing.T, srv *Server, path string) (name, ver string) {
	t.Helper()
	var doc struct {
		Software struct{ Name, Version string } `json:"software"`
	}
	if err := json.Unmarshal(get(t, srv, path).Body.Bytes(), &doc); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
	return doc.Software.Name, doc.Software.Version
}

// TestWhiteLabelHidesBuildIdentityOnPublicSurfaces closes the hole that made
// the white-label toggle cosmetic: the pages stopped naming the software while
// four unauthenticated, edge-routed documents went on spelling its name, exact
// version, commit and build date — and the frontend inlines one of them into
// every server-rendered page.
func TestWhiteLabelHidesBuildIdentityOnPublicSurfaces(t *testing.T) {
	// A build identity that cannot collide with anything else in a body.
	restore := [3]string{version.Version, version.Commit, version.Date}
	version.Version, version.Commit, version.Date = "v9.87.65", "c0ffee1", "2031-02-03T04:05:06Z"
	t.Cleanup(func() { version.Version, version.Commit, version.Date = restore[0], restore[1], restore[2] })

	srv := softwareIdentityServer(t, true)
	leaks := []string{"vidra", "9.87.65", version.Commit, version.Date, version.GoVersion()}
	for _, path := range []string{"/version", "/api/v1/instance", "/api/v1/nodeinfo", "/nodeinfo/2.1"} {
		rec := get(t, srv, path)
		if rec.Code != 200 {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		served := rec.Body.String()
		for name, values := range rec.Header() {
			served += "\n" + name + ": " + strings.Join(values, ",")
		}
		for _, leak := range leaks {
			if strings.Contains(strings.ToLower(served), strings.ToLower(leak)) {
				t.Errorf("GET %s names the build (%q) on a white-labelled instance: %s", path, leak, served)
			}
		}
	}

	// Hidden means emptied, never dropped: each document keeps its shape.
	const emptied = `{"name":"","version":"","commit":"","build_date":"","go":""}`
	if got := strings.TrimSpace(get(t, srv, "/version").Body.String()); got != emptied {
		t.Errorf("/version = %s, want every field present and empty: %s", got, emptied)
	}
	// NodeInfo's schema constrains software.name to ^[a-z0-9-]+$ and requires a
	// version, so those two carry a schema-valid placeholder instead.
	for _, path := range []string{"/api/v1/nodeinfo", "/nodeinfo/2.1"} {
		name, v := softwareBlock(t, srv, path)
		if !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(name) || v == "" {
			t.Errorf("%s software = %q %q, want a NodeInfo-valid placeholder", path, name, v)
		}
	}

	// The one deliberate exception. /schemaz is what `vidra status` and `vidra
	// update` dial on loopback and the edge does not route it: an operator must
	// still be able to ask their own host what it is running.
	if name, v := softwareBlock(t, srv, "/schemaz"); name != "vidra" || v != version.Version {
		t.Errorf("/schemaz software = %q %q, want the running build even when white-labelled", name, v)
	}
}

// TestBuildIdentityIsPublishedByDefault is the other half: an instance that has
// not asked to be white-labelled keeps describing itself exactly as before.
func TestBuildIdentityIsPublishedByDefault(t *testing.T) {
	srv := softwareIdentityServer(t, false)
	var ver versionResponse
	if err := json.Unmarshal(get(t, srv, "/version").Body.Bytes(), &ver); err != nil {
		t.Fatalf("/version: decode: %v", err)
	}
	want := versionResponse{Name: "vidra", Version: version.Version, Commit: version.Commit, BuildDate: version.Date, Go: version.GoVersion()}
	if ver != want {
		t.Errorf("/version = %+v, want the running build %+v", ver, want)
	}
	for _, path := range []string{"/api/v1/instance", "/api/v1/nodeinfo", "/nodeinfo/2.1"} {
		if name, v := softwareBlock(t, srv, path); name != "vidra" || v != version.Version {
			t.Errorf("%s software = %q %q, want vidra %s", path, name, v, version.Version)
		}
	}
}
