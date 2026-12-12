package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"strings"

	"github.com/SIDECHANNEL1/geminus/internal/updates"
)

func (s *Server) latestBetaFile() (string, error) {
	raw, err := s.root.ReadFile(latestBetaName)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// betaVersion returns the newest release visible on the beta channel: the newer
// of latest-beta and latest, so beta never trails behind stable.
func (s *Server) betaVersion() (string, error) {
	stable, stableErr := s.latestVersion()
	if stableErr != nil && !errors.Is(stableErr, fs.ErrNotExist) {
		return "", stableErr
	}
	beta, betaErr := s.latestBetaFile()
	if betaErr != nil && !errors.Is(betaErr, fs.ErrNotExist) {
		return "", betaErr
	}
	switch {
	case stableErr != nil && betaErr != nil:
		return "", fs.ErrNotExist
	case betaErr != nil:
		return stable, nil
	case stableErr != nil:
		return beta, nil
	case updates.Older(beta, stable):
		return stable, nil
	default:
		return beta, nil
	}
}

// channelTipForRelease returns the current tip that a new release of version
// must advance past. Stable releases advance the stable channel ("latest");
// beta prereleases advance the beta channel ("latest-beta" / "latest").
func (s *Server) channelTipForRelease(version string) (string, error) {
	if updates.IsBetaRelease(version) {
		return s.betaVersion()
	}
	return s.latestVersion()
}

// advanceChannelPointers updates the channel pointer files after version has
// been sealed on disk. Beta releases never modify the stable "latest" pointer.
func (s *Server) advanceChannelPointers(version string) error {
	if updates.IsBetaRelease(version) {
		return s.replace(latestBetaName, []byte(version+"\n"))
	}
	if err := s.replace(latestName, []byte(version+"\n")); err != nil {
		return err
	}
	beta, err := s.latestBetaFile()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || updates.Older(beta, version) {
		if err := s.replace(latestBetaName, []byte(version+"\n")); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) channelLatest(w http.ResponseWriter, r *http.Request) answer {
	ch, ok := updates.ParseChannel(r.PathValue("channel"))
	if !ok {
		return refuse(http.StatusNotFound, "unknown release channel: use latest or beta")
	}
	var (
		version string
		err     error
	)
	if ch == updates.ChannelBeta {
		version, err = s.betaVersion()
	} else {
		version, err = s.latestVersion()
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return refuse(http.StatusNotFound, "no release yet")
	case err != nil:
		return s.fail("read the channel release", err)
	}
	return s.serveManifest(w, version)
}

func (s *Server) versions(w http.ResponseWriter, _ *http.Request) answer {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return s.fail("list releases", err)
	}
	var vers []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !updates.IsRelease(name) {
			continue
		}
		if _, _, err := s.readManifest(name); err == nil {
			vers = append(vers, name)
		}
	}
	slices.SortFunc(vers, func(a, b string) int {
		switch {
		case a == b:
			return 0
		case updates.Older(a, b):
			return 1 // newest first
		default:
			return -1
		}
	})
	channels := map[string]string{}
	if v, err := s.latestVersion(); err == nil && v != "" {
		channels[updates.ChannelLatest] = v
	}
	if v, err := s.betaVersion(); err == nil && v != "" {
		channels[updates.ChannelBeta] = v
	}
	cat := updates.Catalog{Channels: channels, Versions: vers}
	raw, err := json.Marshal(cat)
	if err != nil {
		return s.fail("encode version catalog", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
	return ok
}
