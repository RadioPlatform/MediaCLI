package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/term"

	"radioplatform-media-ci/internal/config"
	"radioplatform-media-ci/internal/output"
	"radioplatform-media-ci/internal/upload"
)

const syncListLimit = 25

type syncOptions struct {
	station     string
	folder      string
	jingle      bool
	jingleType  string
	concurrency int
	dryRun      bool
	yes         bool
}

func NewMediaSyncCmd() *cobra.Command {
	var opts syncOptions

	cmd := &cobra.Command{
		Use:   "sync <folder>",
		Short: "Upload the songs in a folder that the station does not have yet",
		Long: `Upload every song in a folder that the station does not have yet.

Songs are compared by their contents, so a song the station already has is
skipped even if it was renamed or is in another folder. Subfolders are kept, and
missing station folders are created. Videos are skipped.

Sync only adds songs. It never deletes, moves or replaces anything on the
station or in the local folder. A song whose file changed, for example because
its tags were edited, is uploaded as a new song.

If a sync is interrupted, run the same command again to continue.

Sync a folder into the station folder with the same name:
  media-cli media sync ./Music

See what would be uploaded without sending anything:
  media-cli media sync ./Music --dry-run

Sync into another station folder, or into the media root:
  media-cli media sync ./Music --folder "High Rotation"
  media-cli media sync ./Music --folder /

Run unattended, for example from cron:
  media-cli media sync ./Music --station "Accra Radio" --yes --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("folder") {
				absolutePath, err := filepath.Abs(args[0])
				if err != nil {
					return err
				}
				opts.folder = filepath.Base(absolutePath)
			}
			return runMediaSync(cmd.Context(), args[0], opts)
		},
	}

	cmd.Flags().StringVar(&opts.station, "station", "", "Station UUID or name")
	cmd.Flags().StringVar(&opts.folder, "folder", "", `Station folder to sync into, or "/" for the media root (default: the local folder's name)`)
	cmd.Flags().BoolVar(&opts.jingle, "jingle", false, "Mark all uploaded files as jingles")
	cmd.Flags().StringVar(&opts.jingleType, "jingle-type", "", "Jingle type (implies --jingle): station_id, sweeper or link")
	cmd.Flags().IntVar(&opts.concurrency, "concurrency", 3, "Files to upload at once (1-20); each file also sends 3 chunks in parallel")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show what would be uploaded without uploading it")
	cmd.Flags().BoolVar(&opts.yes, "yes", false, "Skip the confirmation prompt")

	return cmd
}

func runMediaSync(ctx context.Context, localFolder string, opts syncOptions) error {
	out := output.New(jsonFlag, noColorFlag, debugFlag)

	if opts.jingleType != "" {
		if !validJingleType(opts.jingleType) {
			return syncError(out, "invalid_input", fmt.Errorf("invalid --jingle-type %q: use station_id, sweeper or link", opts.jingleType))
		}
		opts.jingle = true
	}

	cfg, err := config.Load()
	if err != nil {
		return syncError(out, "invalid_config", fmt.Errorf("failed to load config: %w", err))
	}
	if !cfg.HasAPIKey() {
		return missingCredentialsError(out)
	}
	client, err := newAPIClient(cfg, out)
	if err != nil {
		return err
	}

	// Look at the folder first: a wrong path should not cost a server round trip.
	scan, err := upload.ScanFolder(localFolder)
	if err != nil {
		return syncError(out, "invalid_input", err)
	}
	station, err := NewStationResolver(client, cfg, out).Resolve(ctx, opts.station)
	if err != nil {
		return err
	}

	files, unreadable, err := hashSyncFiles(ctx, out, localFolder, scan.Files)
	if err != nil {
		return syncStopped(out, err)
	}
	problems := append(scan.Problems, unreadable...)

	existing, err := client.ExistingMedia(ctx, station.UUID, upload.UniqueHashes(files))
	if err != nil {
		return handleAPIError(out, err)
	}

	plan := upload.BuildSyncPlan(files, existing, upload.SyncOptions{
		StationUUID: station.UUID,
		StationName: station.Name,
		Folder:      strings.Trim(opts.folder, "/"),
		Jingle:      opts.jingle,
		JingleType:  opts.jingleType,
	})
	printSyncPlan(out, plan, len(files), scan.Videos, problems, opts.dryRun)

	summary := &upload.UploadSummary{StationUUID: station.UUID, StationName: station.Name, TotalBytes: plan.TotalBytes}
	stopped := false
	if len(plan.Items) > 0 && !opts.dryRun {
		if !opts.yes && !out.IsJSON() && term.IsTerminal(int(os.Stdin.Fd())) && !confirmSync(out) {
			out.PrintInfo("Sync cancelled.")
			return nil
		}

		uploadCtx, stop := stopOnSignal(ctx)
		showProgress := term.IsTerminal(int(os.Stdout.Fd())) && !out.IsJSON()
		summary = upload.NewExecutor(client, opts.concurrency, showProgress).Execute(uploadCtx, plan.UploadPlan)
		stopped = uploadCtx.Err() != nil
		stop()
	}

	if out.IsJSON() {
		out.PrintJSON(syncResultJSON(plan, summary, len(files), scan.Videos, problems, opts.dryRun, stopped))
	} else if len(plan.Items) > 0 && !opts.dryRun {
		printSyncSummary(out, summary, stopped)
	}

	switch {
	case stopped:
		return errors.New("sync stopped before it finished")
	case summary.FailedCount > 0:
		return fmt.Errorf("sync completed with %d failure(s)", summary.FailedCount)
	case len(problems) > 0:
		return fmt.Errorf("sync could not read %d file(s) or folder(s)", len(problems))
	}
	return nil
}

// hashSyncFiles hashes the files, showing progress in a terminal, and remembers the hashes for the next sync.
func hashSyncFiles(ctx context.Context, out *output.Output, localFolder string, files []upload.SyncFile) ([]upload.SyncFile, []upload.SyncProblem, error) {
	ctx, stop := stopOnSignal(ctx)
	defer stop()

	absoluteFolder, err := filepath.Abs(localFolder)
	if err != nil {
		return nil, nil, err
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		cacheRoot = os.TempDir()
	}
	cache := upload.OpenHashCache(filepath.Join(cacheRoot, "rpmedia-cli"), absoluteFolder)

	var totalBytes int64
	for _, file := range files {
		totalBytes += file.Size
	}

	var onHashed func(int64)
	finish := func() {}
	if len(files) > 0 && term.IsTerminal(int(os.Stdout.Fd())) && !out.IsJSON() {
		progress := mpb.New(mpb.WithWidth(36))
		bar := progress.New(totalBytes,
			mpb.BarStyle().Lbound("▕").Filler("█").Tip("█").Padding("░").Rbound("▏"),
			mpb.BarRemoveOnComplete(),
			mpb.PrependDecorators(decor.Name("Checking "+output.Pluralize(len(files), "song", "songs"), decor.WC{C: decor.DindentRight | decor.DextraSpace})),
			mpb.AppendDecorators(decor.NewPercentage("%d", decor.WC{W: 5, C: decor.DextraSpace})),
		)
		onHashed = bar.IncrInt64
		finish = func() {
			bar.Abort(true)
			progress.Wait()
		}
	}

	hashed, problems, err := upload.HashFiles(ctx, files, cache, min(runtime.NumCPU(), 4), onHashed)
	finish()
	if saveErr := cache.Save(err == nil); saveErr != nil {
		out.PrintDebug("Could not save file hashes for the next sync: " + saveErr.Error())
	}
	return hashed, problems, err
}

// stopOnSignal cancels the context on the first interrupt, so work can be wrapped up; a second one ends the program.
func stopOnSignal(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

func printSyncPlan(out *output.Output, plan *upload.SyncPlan, scanned int, videos []string, problems []upload.SyncProblem, dryRun bool) {
	if out.IsJSON() {
		return
	}

	out.PrintKV("Station", plan.StationName)
	out.PrintKV("Folder", upload.FormatDestinationFolder(plan.ExplicitFolder))
	out.PrintKV("Songs found", fmt.Sprintf("%d", scanned))
	out.PrintKV("Already on station", fmt.Sprintf("%d", plan.OnStation))
	if plan.Duplicates > 0 {
		out.PrintKV("Duplicate copies", fmt.Sprintf("%d", plan.Duplicates))
	}
	if len(videos) > 0 {
		out.PrintKV("Videos skipped", fmt.Sprintf("%d", len(videos)))
	}
	out.PrintKV("To upload", fmt.Sprintf("%d (%s)", len(plan.Items), output.FormatBytes(plan.TotalBytes)))
	out.Println()

	if len(problems) > 0 {
		out.PrintWarning(fmt.Sprintf("%s could not be read:", output.Pluralize(len(problems), "file or folder", "files or folders")))
		for _, problem := range problems[:min(len(problems), syncListLimit)] {
			out.PrintStdErr(fmt.Sprintf("  %s", problem.Error))
		}
		printRemaining(out, len(problems))
		out.Println()
	}

	if dryRun && len(videos) > 0 {
		out.PrintInfo("Skipped because they are videos:")
		for _, video := range videos[:min(len(videos), syncListLimit)] {
			out.Println("  " + video)
		}
		printRemaining(out, len(videos))
		out.Println()
	}

	if len(plan.Items) == 0 {
		if len(problems) == 0 {
			out.PrintOK("✔ Nothing to upload")
		}
		return
	}
	if dryRun {
		for _, item := range plan.Items[:min(len(plan.Items), syncListLimit)] {
			out.Println("  " + item.RelativePath)
		}
		printRemaining(out, len(plan.Items))
		out.Println()
		out.PrintInfo("Dry run: nothing was uploaded.")
	}
}

func printRemaining(out *output.Output, total int) {
	if total > syncListLimit {
		out.PrintInfo(fmt.Sprintf("  ... and %d more", total-syncListLimit))
	}
}

func confirmSync(out *output.Output) bool {
	out.Print("Start the upload? [Y/n] ")
	var response string
	fmt.Scanln(&response)
	response = strings.TrimSpace(strings.ToLower(response))
	return response == "" || response == "y" || response == "yes"
}

func printSyncSummary(out *output.Output, summary *upload.UploadSummary, stopped bool) {
	// The station cannot match a song by its contents until it has processed it,
	// but it does know that this exact upload already finished.
	skipped, skippedBytes := countAlreadyUploaded(summary.Items)
	if sent := summary.SuccessCount - skipped; sent > 0 {
		out.PrintOK(fmt.Sprintf("✔ %s uploaded to %s (%s)",
			output.Pluralize(sent, "song", "songs"),
			summary.StationName,
			output.FormatBytes(summary.UploadedBytes-skippedBytes)))
	}
	if skipped > 0 {
		out.PrintInfo(fmt.Sprintf("↷ %s skipped, already on %s", output.Pluralize(skipped, "song", "songs"), summary.StationName))
	}
	if stopped {
		out.PrintWarning("Sync stopped. Run the same command again to continue.")
		return
	}
	if summary.FailedCount == 0 {
		return
	}

	out.PrintError(fmt.Sprintf("✖ %d failed", summary.FailedCount))
	shown := 0
	for _, result := range summary.Items {
		if result.Success {
			continue
		}
		if shown == syncListLimit {
			break
		}
		shown++
		out.PrintStdErr(fmt.Sprintf("  %s\n    %s", result.Item.RelativePath, result.Error))
	}
	printRemaining(out, summary.FailedCount)
	out.PrintInfo("Run the same command again to retry them.")
}

func syncResultJSON(plan *upload.SyncPlan, summary *upload.UploadSummary, scanned int, videos []string, problems []upload.SyncProblem, dryRun, stopped bool) map[string]interface{} {
	results := uploadResultsJSON(summary.Items)
	if dryRun {
		for _, item := range plan.Items {
			results = append(results, map[string]interface{}{
				"local_path":         item.LocalPath,
				"relative_path":      item.RelativePath,
				"destination_folder": item.DestinationFolder,
				"destination_name":   item.DestinationName,
				"size":               item.Size,
				"jingle":             item.IsJingle,
			})
		}
	}
	if problems == nil {
		problems = []upload.SyncProblem{}
	}
	if videos == nil {
		videos = []string{}
	}

	return map[string]interface{}{
		"station": map[string]string{
			"uuid": plan.StationUUID,
			"name": plan.StationName,
		},
		"folder":             plan.ExplicitFolder,
		"dry_run":            dryRun,
		"stopped":            stopped,
		"total_files":        scanned,
		"already_on_station": plan.OnStation,
		"duplicates":         plan.Duplicates,
		"to_upload":          len(plan.Items),
		"total_bytes":        plan.TotalBytes,
		"uploaded_bytes":     summary.UploadedBytes,
		"succeeded":          summary.SuccessCount,
		"failed":             summary.FailedCount,
		"unreadable":         problems,
		"skipped_videos":     videos,
		"results":            results,
	}
}

func syncStopped(out *output.Output, err error) error {
	if errors.Is(err, context.Canceled) {
		return syncError(out, "stopped", errors.New("Sync stopped. Run the same command again to continue."))
	}
	return syncError(out, "unknown", err)
}

func syncError(out *output.Output, code string, err error) error {
	if out.IsJSON() {
		out.PrintJSONError(map[string]interface{}{
			"success": false,
			"error": map[string]interface{}{
				"code":    code,
				"message": err.Error(),
			},
		})
	} else {
		out.PrintError(err.Error())
	}
	return err
}
