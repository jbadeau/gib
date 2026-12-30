package gib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/daemon"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// ImageSource provides a base image.
type ImageSource interface {
	resolve(ctx context.Context, platforms []v1.Platform, settings registrySettings) ([]base, error)
	check() error
	description() string
}

// base is the image one platform's image is built on.
type base struct {
	image    v1.Image
	platform v1.Platform
}

func platformsOrDefault(platforms []v1.Platform) []v1.Platform {
	if len(platforms) == 0 {
		return []v1.Platform{{OS: "linux", Architecture: "amd64"}}
	}
	return platforms
}

// single is the base a single image is for platforms, as Jib's
// PlatformChecker allows it: only for one platform, and only for the one
// it was built for, unless that platform is linux/amd64, which is Jib's
// default and so may not have been named at all.
func single(img v1.Image, platforms []v1.Platform, name string) ([]base, error) {
	platforms = platformsOrDefault(platforms)
	if len(platforms) != 1 {
		return nil, fmt.Errorf("cannot build for multiple platforms since the base image '%s' is not a manifest list.", name) //nolint:staticcheck // Jib's message, word for word
	}
	p := platforms[0]
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	if (p.Architecture != cfg.Architecture || p.OS != cfg.OS) && (p.Architecture != "amd64" || p.OS != "linux") {
		return nil, fmt.Errorf("the configured platform (%s/%s) doesn't match the platform (%s/%s) of the base image (%s)",
			p.Architecture, p.OS, cfg.Architecture, cfg.OS, name)
	}
	return []base{{image: img, platform: p}}, nil
}

// listed are the images a manifest list holds for platforms, matched by
// architecture and OS as Jib matches them.
func listed(idx v1.ImageIndex, platforms []v1.Platform, name string) ([]base, error) {
	m, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	return listedImages(idx, m.Manifests, platforms, name)
}

func listedImages(idx v1.ImageIndex, manifests []v1.Descriptor, platforms []v1.Platform, name string) ([]base, error) {
	var out []base
	for _, p := range platformsOrDefault(platforms) {
		var found *v1.Descriptor
		for i, d := range manifests {
			if d.Platform != nil && d.Platform.OS == p.OS && d.Platform.Architecture == p.Architecture {
				found = &manifests[i]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("%s is a manifest list, but the list does not contain an image for architecture=%s, os=%s. "+
				"If your intention was to specify a platform for your image, see "+
				"https://github.com/GoogleContainerTools/jib/blob/master/docs/faq.md#how-do-i-specify-a-platform-in-the-manifest-list-or-oci-index-of-a-base-image",
				name, p.Architecture, p.OS)
		}
		img, err := idx.Image(found.Digest)
		if err != nil {
			return nil, err
		}
		out = append(out, base{image: img, platform: p})
	}
	return out, nil
}

// ImageSourceOption configures a registry-based ImageSource.
type ImageSourceOption func(*registrySource)

// WithSourceCredential sets the base image registry's credential, logged
// as coming from source.
func WithSourceCredential(cred Credential, source string) ImageSourceOption {
	return func(s *registrySource) {
		s.creds.known = &cred
		s.creds.knownSource = source
	}
}

// WithSourceCredentials sets explicit username/password credentials for the base image registry.
func WithSourceCredentials(username, password string) ImageSourceOption {
	return WithSourceCredential(Credential{Username: username, Password: password}, "username and password")
}

// WithSourceCredentialHelper sets the credential helper for the base
// image registry: a path to one, or the suffix of a
// docker-credential-<suffix> on the PATH.
func WithSourceCredentialHelper(helper string) ImageSourceOption {
	return func(s *registrySource) { s.creds.helper = helper }
}

// WithSourceInsecure lets the base image registry be reached as
// WithAllowInsecureRegistries lets every registry be.
func WithSourceInsecure() ImageSourceOption {
	return func(s *registrySource) { s.insecure = true }
}

type registrySource struct {
	ref      string
	creds    credentials
	insecure bool
}

// RegistrySource creates an ImageSource that pulls from a registry. A
// registry:// prefix on ref is dropped, as Jib drops it.
func RegistrySource(ref string, opts ...ImageSourceOption) ImageSource {
	s := &registrySource{ref: strings.TrimPrefix(ref, "registry://")}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *registrySource) description() string { return s.ref }

// check fails, as Jib does before it builds anything, for a reference
// it does not parse or a credential helper path that does not exist.
func (s *registrySource) check() error {
	if _, err := parseReference(s.ref); err != nil {
		return err
	}
	return s.creds.check()
}

// resolve pulls the base image's manifest as Jib's PullBaseImageStep
// does: from each mirror of its registry first, then from the registry
// without credentials, and only when that is refused, with them. The
// mirrors are Jib's (WithRegistryMirrors), then those registries.conf
// names (pullSources), and the registry is where registries.conf puts
// it.
func (s *registrySource) resolve(ctx context.Context, platforms []v1.Platform, settings registrySettings) ([]base, error) {
	ref, err := parseReference(s.ref)
	if err != nil {
		return nil, err
	}
	settings.allowInsecure = settings.allowInsecure || s.insecure
	log := settings.log
	log.log(LevelProgress, "Getting manifest for base image %s...", ref)

	// What registries.conf blocks is refused before any mirror is tried.
	sources, err := pullSources(ref.containers())
	if err != nil {
		return nil, err
	}
	desc, err := s.fromMirrors(ctx, ref, settings)
	if desc == nil {
		desc, err = s.fromSources(ctx, ref, sources, settings)
	}
	if err != nil {
		return nil, err
	}
	log.log(LevelLifecycle, "Using base image with digest: %s", desc.Digest)
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return nil, err
		}
		return listed(idx, platforms, s.ref)
	}
	img, err := desc.Image()
	if err != nil {
		return nil, err
	}
	return single(img, platforms, s.ref)
}

// fromMirrors is the base image's manifest from the first mirror of its
// registry Jib's configuration names that has it, without credentials,
// or nil.
func (s *registrySource) fromMirrors(ctx context.Context, ref reference, settings registrySettings) (*remote.Descriptor, error) {
	for _, m := range settings.mirrors[ref.registry] {
		settings.log.log(LevelDebug, "mirror config: %s --> %s", ref.registry, m)
		mr := ref
		mr.registry = m
		if desc := fromMirror(ctx, m, mr, settings); desc != nil {
			return desc, nil
		}
	}
	return nil, nil
}

// fromMirror is the base image's manifest from the mirror at, where ref
// names it, without credentials, or nil.
func fromMirror(ctx context.Context, at string, ref reference, settings registrySettings) *remote.Descriptor {
	settings.log.log(LevelInfo, "trying mirror %s for the base image", at)
	desc, err := get(ctx, ref, settings, remote.WithAuth(authn.Anonymous))
	if err != nil {
		settings.log.log(LevelDebug, "failed to get manifest from mirror %s: %s", at, err)
		return nil
	}
	settings.log.log(LevelInfo, "pulled manifest from mirror %s", at)
	return desc
}

// fromSources is the base image's manifest from the first mirror
// registries.conf names that has it, without credentials, else from its
// registry, where registries.conf puts it: without credentials first,
// and only when that is refused, with them. The credentials given for
// the base image are its registry's, and are not sent to another
// registries.conf puts in its place, which is asked with what is found
// for it alone.
func (s *registrySource) fromSources(ctx context.Context, ref reference, sources []pullSource, settings registrySettings) (*remote.Descriptor, error) {
	for _, src := range sources {
		at, err := src.at()
		if err != nil {
			return nil, err
		}
		in := settings
		in.allowInsecure = in.allowInsecure || src.insecure
		in.namespace = src.namespace
		if src.mirror {
			if desc := fromMirror(ctx, src.ref, at, in); desc != nil {
				return desc, nil
			}
			continue
		}
		desc, err := get(ctx, at, in, remote.WithAuth(authn.Anonymous))
		if unauthorized(err) {
			in.log.log(LevelLifecycle, "The base image requires auth. Trying again for %s...", at)
			creds := s.creds
			if at.registry != ref.registry {
				creds = credentials{}
			}
			desc, err = get(ctx, at, in, remote.WithAuthFromKeychain(creds.keychain(at, in.log)))
		}
		return desc, err
	}
	return nil, nil
}

func get(ctx context.Context, ref reference, settings registrySettings, auth remote.Option) (*remote.Descriptor, error) {
	n, err := ref.name(settings.allowInsecure)
	if err != nil {
		return nil, err
	}
	return remote.Get(n, settings.options(ctx, ref, auth)...)
}

// unauthorized reports whether a registry refused err's request for its
// credentials: 401 or 403, as Jib's RegistryUnauthorizedException.
func unauthorized(err error) bool {
	var t *transport.Error
	return errors.As(err, &t) && (t.StatusCode == http.StatusUnauthorized || t.StatusCode == http.StatusForbidden)
}

type localSource struct {
	path           string
	directory      bool
	indexPlatforms []v1.Platform
}

// LocalSourceOption configures a tarball or OCI directory base.
type LocalSourceOption func(*localSource)

// TarSourceOption is retained for callers of TarSource.
type TarSourceOption = LocalSourceOption

// WithIndexPlatforms requests platforms from a local source. Every
// requested platform must be present, even for a single-image base.
func WithIndexPlatforms(platforms ...Platform) LocalSourceOption {
	return func(s *localSource) {
		for _, p := range platforms {
			s.indexPlatforms = append(s.indexPlatforms, v1.Platform{OS: p.OS, Architecture: p.Architecture})
		}
	}
}

// TarSource reads a docker-save archive or a tarred OCI layout.
func TarSource(path string, opts ...TarSourceOption) ImageSource {
	return newLocalSource(path, false, opts)
}

// OCISource reads an unpacked OCI layout.
func OCISource(path string, opts ...LocalSourceOption) ImageSource {
	return newLocalSource(path, true, opts)
}

func newLocalSource(path string, directory bool, opts []LocalSourceOption) *localSource {
	s := &localSource{path: path, directory: directory}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *localSource) description() string { return s.path }

func (s *localSource) check() error {
	if s.directory && s.path == "" {
		return errors.New("missing OCI directory path")
	}
	return nil
}

func (s *localSource) resolve(_ context.Context, platforms []v1.Platform, _ registrySettings) ([]base, error) {
	if len(s.indexPlatforms) > 0 {
		platforms = s.indexPlatforms
	}
	if s.directory {
		a, err := openOCI(s.path)
		if err != nil {
			return nil, err
		}
		return s.layoutBases(a, a.directoryIndex, platforms)
	}

	// Prefer manifest.json for docker-save archives, as Jib does.
	img, err := tarball.ImageFromPath(s.path, nil)
	if err == nil {
		return s.localImage(img, platforms)
	}
	a, aerr := openArchive(s.path)
	if aerr != nil {
		return nil, err
	}
	idx, ok := a.files["index.json"]
	if !ok {
		return nil, err
	}
	raw, err := a.read(idx)
	if err != nil {
		return nil, err
	}
	return s.layoutBases(a, raw, platforms)
}

// A local image determines the platform only when none was requested.
// In particular, an explicit linux/amd64 must match like any other pair.
func (s *localSource) localImage(img v1.Image, requested []v1.Platform) ([]base, error) {
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	actual := v1.Platform{OS: cfg.OS, Architecture: cfg.Architecture}
	for _, p := range requested {
		if p.OS != actual.OS || p.Architecture != actual.Architecture {
			return nil, fmt.Errorf("%s: requested platform %s is unavailable, base image is %s", s.path, p.String(), actual.String())
		}
	}
	if actual.OS == "" && actual.Architecture == "" {
		actual = platformsOrDefault(nil)[0]
	}
	return []base{{image: img, platform: actual}}, nil
}

// Buildx may wrap a platform index in a single named descriptor and
// list attestations alongside images. Count only runnable images.
func (s *localSource) layoutBases(a *archive, raw []byte, platforms []v1.Platform) ([]base, error) {
	var idx v1.ImageIndex = &rawIndex{a: a, raw: raw, mediaType: types.OCIImageIndex}
	m, err := idx.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	runnable := baseDescriptors(m.Manifests)
	if len(runnable) == 1 && runnable[0].MediaType.IsIndex() {
		idx, err = idx.ImageIndex(runnable[0].Digest)
		if err != nil {
			return nil, err
		}
		m, err = idx.IndexManifest()
		if err != nil {
			return nil, err
		}
		runnable = baseDescriptors(m.Manifests)
	}
	if len(runnable) > 1 && len(tagged(runnable)) > 0 && !distinctPlatforms(runnable) {
		return nil, fmt.Errorf("%s: multiple named images in OCI layout", s.path)
	}
	switch len(runnable) {
	case 0:
		return nil, fmt.Errorf("%s: no runnable image in OCI layout", s.path)
	case 1:
		img, err := idx.Image(runnable[0].Digest)
		if err != nil {
			return nil, err
		}
		return s.localImage(img, platforms)
	}
	return listedImages(idx, runnable, platforms, s.path)
}

// Ignore attestations before counting tags or deciding whether a
// descriptor is the sole index wrapping the images.
func baseDescriptors(ds []v1.Descriptor) []v1.Descriptor {
	var out []v1.Descriptor
	for _, d := range ds {
		if d.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
			continue
		}
		if d.MediaType.IsImage() || d.MediaType.IsIndex() {
			out = append(out, d)
		}
	}
	return collapseAliases(out)
}

// A flat index may name each platform's image separately. A platform
// selection is unambiguous only if it identifies a single image.
func distinctPlatforms(ds []v1.Descriptor) bool {
	seen := map[Platform]bool{}
	for _, d := range ds {
		if d.Platform == nil || !d.MediaType.IsImage() {
			return false
		}
		p := Platform{OS: d.Platform.OS, Architecture: d.Platform.Architecture}
		if seen[p] {
			return false
		}
		seen[p] = true
	}
	return true
}

type scratchSource struct{}

func (s *scratchSource) description() string { return "scratch" }

func (s *scratchSource) check() error { return nil }

// resolve is an empty image for every platform, as Jib builds from
// scratch: each image takes its platform from what it is built for.
func (s *scratchSource) resolve(_ context.Context, platforms []v1.Platform, settings registrySettings) ([]base, error) {
	settings.log.log(LevelProgress, "Getting scratch base image...")
	platforms = platformsOrDefault(platforms)
	out := make([]base, len(platforms))
	for i, p := range platforms {
		out[i] = base{image: empty.Image, platform: p}
	}
	return out, nil
}

type dockerSource struct {
	ref string
}

// DockerDaemonSource creates an ImageSource that reads an image from the
// Docker daemon, as Jib reads one it has the daemon save.
func DockerDaemonSource(ref string) ImageSource {
	return &dockerSource{ref: ref}
}

func (s *dockerSource) description() string { return s.ref }

func (s *dockerSource) check() error {
	_, err := name.ParseReference(s.ref)
	return err
}

func (s *dockerSource) resolve(ctx context.Context, platforms []v1.Platform, settings registrySettings) ([]base, error) {
	settings.log.log(LevelProgress, "Getting image from Docker daemon...")
	ref, err := name.ParseReference(s.ref)
	if err != nil {
		return nil, err
	}
	img, err := daemon.Image(ref, daemon.WithContext(ctx), daemon.WithFileBufferedOpener())
	if err != nil {
		return nil, err
	}
	return single(saved{img}, platforms, s.ref)
}

// saved is an image the daemon saved, its config the one it saved
// rather than the one the daemon describes.
type saved struct{ v1.Image }

func (s saved) ConfigFile() (*v1.ConfigFile, error) {
	raw, err := s.RawConfigFile()
	if err != nil {
		return nil, err
	}
	return v1.ParseConfigFile(bytes.NewReader(raw))
}
