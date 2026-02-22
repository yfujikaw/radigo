package radigo

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/briandowns/spinner"
	"github.com/mitchellh/cli"
	"github.com/olekukonko/tablewriter"
	"github.com/yyoshiki41/go-radiko"
	"github.com/yyoshiki41/radigo/internal"
)

type recCommand struct {
	ui cli.Ui
}

func (c *recCommand) Run(args []string) int {
	var stationID, start, areaID, fileType string

	f := flag.NewFlagSet("rec", flag.ContinueOnError)
	f.StringVar(&stationID, "id", "", "id")
	f.StringVar(&start, "start", "", "start")
	f.StringVar(&start, "s", "", "start")
	f.StringVar(&areaID, "area", "", "area")
	f.StringVar(&areaID, "a", "", "area")
	f.StringVar(&fileType, "output", AudioFormatAAC, "output")
	f.StringVar(&fileType, "o", AudioFormatAAC, "output")
	f.Usage = func() { c.ui.Error(c.Help()) }
	if err := f.Parse(args); err != nil {
		return 1
	}

	if stationID == "" {
		c.ui.Error("StationID is empty.")
		return 1
	}
	startTime, err := time.ParseInLocation(datetimeLayout, start, location)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Invalid start time format '%s': %s", start, err))
		return 1
	}
	if err := validateTimeshiftStartTime(startTime); err != nil {
		c.ui.Error(err.Error())
		return 1
	}
	if fileType != AudioFormatAAC && fileType != AudioFormatMP3 {
		c.ui.Error(fmt.Sprintf(
			"Unsupported audio format: %s", fileType))
		return 1
	}

	output, err := NewOutputConfig(
		fmt.Sprintf("%s-%s", startTime.In(location).Format(datetimeLayout), stationID),
		fileType)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to configure output: %s", err))
		return 1
	}
	if err := output.SetupDir(); err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to setup the output dir: %s", err))
		return 1
	}
	if output.IsExist() {
		c.ui.Error(fmt.Sprintf(
			"the output file already exists: %s", output.AbsPath()))
		return 1
	}

	c.ui.Output("Now downloading.. ")
	spin := spinner.New(spinner.CharSets[9], time.Second)
	spin.Start()
	defer spin.Stop()

	ctx, ctxCancel := context.WithCancel(context.Background())
	defer ctxCancel()

	client, err := getClient(ctx, areaID)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to construct a radiko Client: %s", err))
		return 1
	}

	_, err = client.AuthorizeToken(ctx)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to get auth_token: %s", err))
		return 1
	}

	pg, err := client.GetProgramByStartTime(ctx, stationID, startTime)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to get the program: %s", err))
		return 1
	}
	table := tablewriter.NewWriter(os.Stdout)
	table.SetHeader([]string{"STATION ID", "TITLE"})
	table.Append([]string{stationID, pg.Title})
	fmt.Print("\n")
	table.Render()

	uri, err := client.TimeshiftPlaylistM3U8(ctx, stationID, startTime)
	if err != nil {
		// Fallback for API contract changes observed in browser playback flow.
		if strings.Contains(err.Error(), "illegal parameter") {
			chunklist, compatErr := getTimeshiftChunklistCompat(ctx, client, stationID, pg, 0)
			if compatErr == nil {
				return c.recordFromChunklist(ctx, output, chunklist)
			}
			c.ui.Error(fmt.Sprintf(
				"Failed to get playlist.m3u8: %s", describeTimeshiftError(fmt.Errorf("%v | compat retry failed: %v", err, compatErr), startTime)))
			return 1
		}
		c.ui.Error(fmt.Sprintf(
			"Failed to get playlist.m3u8: %s", describeTimeshiftError(err, startTime)))
		return 1
	}

	chunklist, err := radiko.GetChunklistFromM3U8(uri)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to get chunklist: %s", err))
		return 1
	}
	if shouldExpandChunklist(pg, chunklist) {
		expanded, compatErr := getTimeshiftChunklistCompat(ctx, client, stationID, pg, 0)
		if compatErr != nil {
			c.ui.Error(fmt.Sprintf(
				"Failed to expand timeshift chunks: %s", compatErr))
			return 1
		}
		chunklist = expanded
	}

	return c.recordFromChunklist(ctx, output, chunklist)
}

func (c *recCommand) recordFromChunklist(ctx context.Context, output *OutputConfig, chunklist []string) int {

	aacDir, err := output.TempAACDir()
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to create the aac dir: %s", err))
		return 1
	}
	defer os.RemoveAll(aacDir) // clean up

	if err := internal.BulkDownload(chunklist, aacDir); err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to download aac files: %s", err))
		return 1
	}

	concatedFile, err := ConcatAACFilesFromList(ctx, aacDir)
	if err != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to concat aac files: %s", err))
		return 1
	}

	var retErr error
	switch output.AudioFormat() {
	case AudioFormatAAC:
		retErr = os.Rename(concatedFile, output.AbsPath())
	case AudioFormatMP3:
		retErr = ConvertAACtoMP3(ctx, concatedFile, output.AbsPath())
	}
	if retErr != nil {
		c.ui.Error(fmt.Sprintf(
			"Failed to output a result file: %s", retErr))
		return 1
	}

	c.ui.Output(fmt.Sprintf("Completed!\n%s", output.AbsPath()))
	return 0
}

func (c *recCommand) Synopsis() string {
	return "Record a radiko program"
}

func (c *recCommand) Help() string {
	return strings.TrimSpace(`
Usage: radigo rec [options]
  Record a radiko program.
Options:
  -id=name                 Station id
  -start,s=201610101000    Start time
  -area,a=name             Area id
  -output,o=aac            Output file type (aac, mp3)
`)
}

func validateTimeshiftStartTime(start time.Time) error {
	now := time.Now().In(location)
	if start.After(now) {
		return fmt.Errorf("start time is in the future: %s", start.In(location).Format(datetimeLayout))
	}

	// Radiko TimeFree generally allows replay within about one week.
	// Fail fast here to avoid opaque XML errors from the upstream API.
	const availableWindow = 8 * 24 * time.Hour
	if now.Sub(start) > availableWindow {
		return fmt.Errorf(
			"start time is too old for TimeFree: %s (TimeFree replay window is usually about 1 week)",
			start.In(location).Format(datetimeLayout),
		)
	}
	return nil
}

func describeTimeshiftError(err error, start time.Time) string {
	msg := err.Error()
	if strings.Contains(msg, "expected element type <radiko> but have <Error>") {
		return fmt.Sprintf(
			"radiko API returned an error response for start=%s; the program may be outside the TimeFree replay window or unavailable in your area",
			start.In(location).Format(datetimeLayout),
		)
	}
	if strings.Contains(msg, "illegal parameter") || strings.Contains(msg, "status=405") {
		return fmt.Sprintf(
			"radiko API rejected the playlist request for start=%s; API parameters may have changed or the program may not be streamable now (%s)",
			start.In(location).Format(datetimeLayout),
			msg,
		)
	}
	return msg
}

func shouldExpandChunklist(pg *radiko.Prog, chunklist []string) bool {
	durSec, err := strconv.Atoi(pg.Dur)
	if err != nil || durSec <= 0 {
		return false
	}
	// New timeshift API can return only a short 15s playback window.
	// If the chunk count is much smaller than expected, fetch with seek windows.
	return len(chunklist)*8 < durSec
}

