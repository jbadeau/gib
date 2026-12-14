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
// as ref names it where registries.conf says nothing of it. Each place is
// asked with the credentials of the default keychain, as crane asks. What
// a place answers for an image named by its digest is held to that
// digest, and one that answers otherwise is passed over; so is one that
// fails to give the rest of an image named by its digest, which every
// place holds alike. The tarball names the image as ref does, wherever
// its bytes came from.
func Pull(ctx context.Context, ref string, platform *v1.Platform, path string, log LogHandler) error {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return fmt.Errorf("parsing reference %q: %w", ref, err)
	}
	_, pinned := parsed.(name.Digest)
	sources, err := pullSources(ref)
	if err != nil {
		return err
	}
	var errs []error
	for i, src := range sources {
		desc, err := manifestOf(ctx, src, platform)
		if err != nil {
			log.log(LevelDebug, "failed to get manifest from %s: %s", src.ref, err)
			errs = append(errs, err)
			continue
		}
		if src.mirror {
			log.log(LevelInfo, "pulled manifest from mirror %s", src.ref)
		}
		err = save(desc, ref, path)
		if err == nil {
			return nil
		}
		// A tag may name another image elsewhere: the one whose manifest
		// was taken is the one pulled, or none.
		if !pinned || i == len(sources)-1 {
			return err
		}
		log.log(LevelDebug, "failed to pull %s: %s", src.ref, err)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// save writes the image desc is, for the platform it was got for, to
// path, named ref, as crane pull writes it.
func save(desc *remote.Descriptor, ref, path string) error {
	img, err := desc.Image()
	if err != nil {
		return err
	}
	if err := crane.MultiSave(map[string]v1.Image{ref: img}, path); err != nil {
		return fmt.Errorf("saving tarball %s: %w", path, err)
	}
	return nil
}

// manifestOf is the manifest src holds, got for platform.
func manifestOf(ctx context.Context, src pullSource, platform *v1.Platform) (*remote.Descriptor, error) {
	var nameOpts []name.Option
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
	if src.insecure {
		nameOpts = append(nameOpts, name.Insecure)
	}
	ref, err := name.ParseReference(src.ref, nameOpts...)
	if err != nil {
		return nil, fmt.Errorf("parsing reference %q: %w", src.ref, err)
	}
	if src.configured {
		t := remote.DefaultTransport.(*http.Transport).Clone()
		var rt http.RoundTripper = t
		if src.insecure {
			t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // only where registries.conf says the place is insecure
		} else {
			rt = secure{next: t}
		}
		opts = append(opts, remote.WithTransport(namespaced{host: ref.Context().RegistryStr(), ns: src.namespace, next: rt}))
	}
	if platform != nil {
		opts = append(opts, remote.WithPlatform(*platform))
	}
	return remote.Get(ref, opts...)
}
