package main

import (
	"fmt"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/spf13/cobra"

	"github.com/jbadeau/gib"
)

func newPullCmd() *cobra.Command {
	var platform string
	cmd := &cobra.Command{
		Use:   "pull [--platform <os>/<arch>] <image> <tarball>",
		Short: "Pull an image into a tarball, as crane pull writes it, through registries.conf's mirrors",
		Long: `Pull the image <image> names into <tarball>, byte for byte as
` + "`crane pull --platform <platform> -- <image> <tarball>`" + ` writes it: a
docker-save tarball of the image, or of an index the image for --platform
(os/arch[/variant][:osversion], linux/amd64 where it is not given).

The image is pulled through the mirrors registries.conf names for its
registry, as Podman, Buildah and skopeo pull it (containers-registries.conf(5)):
the file CONTAINERS_REGISTRIES_CONF names, else the user's, else
/etc/containers/registries.conf. Each mirror is tried in order, then the
registry; a registry registries.conf blocks is refused. An image named by
its digest is held to it wherever it comes from, and the tarball names the
image as <image> does.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p *v1.Platform
			if platform != "" && platform != "all" {
				parsed, err := v1.ParsePlatform(platform)
				if err != nil {
					return err
				}
				p = parsed
			}
			stderr := cmd.ErrOrStderr()
			return gib.Pull(cmd.Context(), args[0], p, args[1], func(e gib.LogEvent) {
				_, _ = fmt.Fprintln(stderr, e.Message)
			})
		},
	}
	cmd.Flags().StringVar(&platform, "platform", "", "the platform of an index's image to pull, os/arch[/variant][:osversion]")
	return cmd
}
