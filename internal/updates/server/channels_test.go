package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/updates"
)

func TestBetaChannelIsolationPromotionAndVersionsCatalog(t *testing.T) {
	s := newSite(t)
	s.release("0.7.0", map[string]string{"linux-amd64": "stable-0.7.0"})
	s.release("0.8.0-beta.1", map[string]string{"linux-amd64": "beta-0.8.0-1"})

	// Stable latest must remain 0.7.0; beta channel must serve 0.8.0-beta.1.
	var stableM, betaM updates.Manifest
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "GET", base+"latest", "")), &stableM); err != nil {
		t.Fatal(err)
	}
	if stableM.Version != "0.7.0" || !stableM.Verify(public) {
		t.Fatalf("stable latest = %+v, want 0.7.0", stableM)
	}
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "GET", base+"channel/beta/latest", "")), &betaM); err != nil {
		t.Fatal(err)
	}
	if betaM.Version != "0.8.0-beta.1" || !betaM.Verify(public) {
		t.Fatalf("beta latest = %+v, want 0.8.0-beta.1", betaM)
	}

	// Next beta advances beta channel without touching stable.
	s.release("0.8.0-beta.2", map[string]string{"linux-amd64": "beta-0.8.0-2"})
	var betaM2 updates.Manifest
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "GET", base+"channel/beta/latest", "")), &betaM2); err != nil {
		t.Fatal(err)
	}
	if betaM2.Version != "0.8.0-beta.2" {
		t.Fatalf("beta latest = %q, want 0.8.0-beta.2", betaM2.Version)
	}
	if got := s.want(http.StatusOK, "GET", base+"latest", ""); !containsVersion(got, "0.7.0") {
		t.Fatalf("stable latest was mutated: %s", got)
	}

	// Versions catalog lists both channels and all published versions newest-first.
	client := &updates.Client{
		Base:   s.srv.URL + updates.Path,
		Secret: secret,
		Key:    public,
		HTTP:   s.srv.Client(),
		Now:    func() time.Time { return s.now },
	}
	cat, err := client.Versions(context.Background())
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if cat.Channels[updates.ChannelLatest] != "0.7.0" || cat.Channels[updates.ChannelBeta] != "0.8.0-beta.2" {
		t.Fatalf("unexpected channels: %+v", cat.Channels)
	}
	if len(cat.Versions) != 3 || cat.Versions[0] != "0.8.0-beta.2" || cat.Versions[1] != "0.8.0-beta.1" || cat.Versions[2] != "0.7.0" {
		t.Fatalf("unexpected versions order: %+v", cat.Versions)
	}

	// Pinning to an older exact version works via Client.Manifest.
	pinned, err := client.Manifest(context.Background(), "0.7.0")
	if err != nil || pinned.Version != "0.7.0" {
		t.Fatalf("Manifest(0.7.0) = (%+v, %v)", pinned, err)
	}

	// Publishing stable 0.8.0 advances BOTH latest and beta channels.
	s.release("0.8.0", map[string]string{"linux-amd64": "stable-0.8.0"})
	gotLatest, err := client.LatestForChannel(context.Background(), updates.ChannelLatest)
	if err != nil || gotLatest.Version != "0.8.0" {
		t.Fatalf("latest after stable 0.8.0 = (%q, %v)", gotLatest.Version, err)
	}
	gotBeta, err := client.LatestForChannel(context.Background(), updates.ChannelBeta)
	if err != nil || gotBeta.Version != "0.8.0" {
		t.Fatalf("beta after stable 0.8.0 = (%q, %v)", gotBeta.Version, err)
	}
}

func containsVersion(raw, v string) bool {
	var m updates.Manifest
	return json.Unmarshal([]byte(raw), &m) == nil && m.Version == v
}
