package gib

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Pull writes the image ref names to path as `crane pull --platform
// <platform> -- <ref> <path>` writes it, byte for byte: a docker-save
// tarball of the image, of an index the image for platform, tagged ref,
// or, where ref names a digest, ref's repository tagged i-was-a-digest.
// A nil platform is go-containerregistry's default, linux/amd64.
//
// The image is pulled from the first of the places registries.conf says
// it is (pullSources) that answers its manifest, and from the registry
// as ref names it where registries.conf says nothing of it. Its layers
// are pulled from that same place. Each place is asked with the
// credentials of the default keychain, as crane asks. What a place
// answers for an image named by its digest is held to that digest, and
// one that answers otherwise is passed over; the tarball names the image
// as ref does, wherever its bytes came from.
func Pull(ctx context.Context, ref string, platform *v1.Platform, path string, log LogHandler) error {
	if _, err := name.ParseReference(ref); err != nil {
		return fmt.Errorf("parsing reference %q: %w", ref, err)
	}
	sources, err := pullSources(ref)
	if err != nil {
		return err
	}
	var errs []error
	for _, src := range sources {
		img, err := pullFrom(ctx, src, platform)
		if err != nil {
			log.log(LevelDebug, "failed to pull %s: %s", src.ref, err)
			errs = append(errs, err)
			continue
		}
		if src.mirror {
			log.log(LevelInfo, "pulled manifest from mirror %s", src.ref)
		}
		if err := crane.MultiSave(map[string]v1.Image{ref: img}, path); err != nil {
			return fmt.Errorf("saving tarball %s: %w", path, err)
		}
		return nil
	}
	return errors.Join(errs...)
}

// pullFrom is the image src holds for platform, its manifest pulled.
func pullFrom(ctx context.Context, src pullSource, platform *v1.Platform) (v1.Image, error) {
	var nameOpts []name.Option
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
	if src.insecure {
		nameOpts = append(nameOpts, name.Insecure)
	}
	ref, err := name.ParseReference(src.ref, nameOpts...)
	if err != nil {
		return nil, fmt.Errorf("parsing reference %q: %w", src.ref, err)
	}
	if src.insecure || src.namespace != "" {
		t := remote.DefaultTransport.(*http.Transport).Clone()
		if src.insecure {
			t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // only where registries.conf says the place is insecure
		}
		opts = append(opts, remote.WithTransport(namespaced{host: ref.Context().RegistryStr(), ns: src.namespace, next: t}))
	}
	if platform != nil {
		opts = append(opts, remote.WithPlatform(*platform))
	}
	desc, err := remote.Get(ref, opts...)
	if err != nil {
		return nil, err
	}
	return desc.Image()
}
