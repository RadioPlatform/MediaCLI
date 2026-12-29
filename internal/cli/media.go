package cli

import (
	"github.com/spf13/cobra"
)

func NewMediaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "media",
		Short: "Manage media files",
		Long:  `Upload, sync and list media files on radio stations.`,
	}

	cmd.AddCommand(NewMediaUploadCmd())
	cmd.AddCommand(NewMediaSyncCmd())
	cmd.AddCommand(NewMediaListCmd())

	return cmd
}
