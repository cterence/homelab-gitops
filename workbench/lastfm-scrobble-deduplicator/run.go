package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

func Run(ctx context.Context, c *Config) (retErr error) {
	err := c.checkConfig()
	if err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	if c.CanDelete {
		slog.Info("⚠️ Scrobble deletion enabled")
	} else {
		slog.Info("Scrobble deletion disabled")
	}

	err = initApp(ctx, c)
	if err != nil {
		return fmt.Errorf("failed to init app: %w", err)
	}

	c.handleInterrupts(ctx)

	// The deletion record (CSV) must be written on success and on error:
	// deletions that already happened are irreversible on Last.fm, and the
	// operator needs the list to review or reverse them. Defer finishRun
	// so it runs even when a later step fails. Both the scan error and any
	// export error are preserved.
	defer func() {
		if ferr := finishRun(ctx, c); ferr != nil {
			if retErr == nil {
				retErr = fmt.Errorf("failed to finish run: %w", ferr)
			} else {
				slog.Error("failed to finish run", "error", ferr)
			}
		}
	}()

	err = login(c.taskCtx, c)
	if err != nil {
		return fmt.Errorf("failed to login to Last.fm: %w", err)
	}

	startPage, err := getStartPage(c)
	if err != nil {
		if errors.Is(err, ErrNoScrobbles) {
			slog.Info(ErrNoScrobbles.Error())
			return nil
		}

		return fmt.Errorf("failed to get starting page: %w", err)
	}

	userTrackDurations, err := getUserTrackDurations(c.DataDir)
	if err != nil {
		slog.Warn("failed to get user track durations, continuing without them", "error", err)

		userTrackDurations = make(durationByTrackByArtist, 0)
	}

	c.unknownTrackDurations = make(durationByTrackByArtist, 0)

	endPage := 1
	if err := processScrobblesFromStartToEndPage(c.taskCtx, c, startPage, endPage, userTrackDurations); err != nil {
		return fmt.Errorf("error when processing scrobbles: %w", err)
	}

	slog.Info("Processing complete!")
	slog.Info("Exiting")

	return nil
}
