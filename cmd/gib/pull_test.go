package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullCmd_WritesWhatCranePullWritesThroughAMirror(t *testing.T) {
	origin := httptest.NewServer(registry.New())
	defer origin.Close()
	mirror := httptest.NewServer(registry.New())
	defer mirror.Close()
	host := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	idx, err := random.Index(64, 1, 2)
	require.NoError(t, err)
	at, err := name.ParseReference(host(mirror) + "/acme/base:1")
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(at, idx))
	d, err := idx.Digest()
	require.NoError(t, err)
	ref := host(origin) + "/acme/base@" + d.String()
	dir := t.TempDir()
	conf := filepath.Join(dir, "registries.conf")
	require.NoError(t, os.WriteFile(conf, []byte("[[registry]]\nlocation = \""+host(origin)+"\"\ninsecure = true\n[[registry.mirror]]\nlocation = \""+host(mirror)+"\"\ninsecure = true\n"), 0o600))
	t.Setenv("CONTAINERS_REGISTRIES_CONF", conf)
	out := filepath.Join(dir, "base.tar")

	var stderr bytes.Buffer
	code := run(context.Background(), []string{"pull", "--platform", "linux/amd64", "--", ref, out}, nil, &bytes.Buffer{}, &stderr)

	require.Equal(t, 0, code, stderr.String())
	desc, err := remote.Get(at.Context().Digest(d.String()), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	require.NoError(t, err)
	img, err := desc.Image()
	require.NoError(t, err)
	want := filepath.Join(dir, "crane.tar")
	require.NoError(t, crane.MultiSave(map[string]v1.Image{ref: img}, want))
	wantBytes, err := os.ReadFile(want)
	require.NoError(t, err)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, wantBytes, got)
}

func TestPullCmd_TakesAnImageAndATarball(t *testing.T) {
	cmd := newPullCmd()
	cmd.SetArgs([]string{"alpine"})
	require.Error(t, cmd.Execute())
}
