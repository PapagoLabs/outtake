// Copyright (c) 2027 - Nicholas Fedor <nick@nickfedor.com>
// SPDX-License-Identifier: AGPL-3.0-or-later

package ffmpeg

import (
	"errors"
	"time"
)

// ExecFFmpeg runs the ffmpeg and ffprobe binaries.
type ExecFFmpeg struct {
	ffmpegPath  string
	ffprobePath string
	timeout     time.Duration
	threads     int
}

const (
	// minTimeout is the shortest deadline a run that scales with its clip gets.
	minTimeout = 30 * time.Minute

	// timeoutScale is how many times a clip's length a run that scales with
	// its clip may take. A 4K encode on a slow CPU runs many times slower than
	// the clip plays.
	timeoutScale = 20

	// hevcTimeoutScale is timeoutScale for an HEVC encode. x265 at the slow
	// preset ran at about 6.4 times a 4K clip's length on a fast desktop CPU,
	// so a slower host needs far more room than an H.264 encode does.
	hevcTimeoutScale = 60

	// waitDelay bounds how long a killed ffmpeg may hold its output open before
	// the run returns anyway.
	waitDelay = 10 * time.Second
)

var (
	// ErrTimeout reports an ffmpeg run that was stopped at its deadline.
	ErrTimeout = errors.New("ffmpeg ran past its time limit")

	// ErrNotStarted reports an ffmpeg that could not be started at all, such
	// as a binary missing from the configured path.
	ErrNotStarted = errors.New("ffmpeg could not be started")

	// ErrProbeFailed reports a file ffprobe could not describe, whether the
	// file is damaged or ffprobe itself could not run.
	ErrProbeFailed = errors.New("ffprobe could not read the file")
)

// NewExecFFmpeg creates a new FFmpeg executor whose deadline scales with the
// length of each clip.
//
// Parameters:
//   - ffmpegPath: Path to the ffmpeg binary.
//   - ffprobePath: Path to the ffprobe binary.
//
// Returns:
//   - exec: The executor.
func NewExecFFmpeg(ffmpegPath, ffprobePath string) *ExecFFmpeg {
	return &ExecFFmpeg{
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
		timeout:     0,
		threads:     0,
	}
}

// WithThreads returns a copy of the executor that bounds the threads each run
// decodes, filters, and encodes with.
//
// Without a bound, FFmpeg sizes its thread pools from every CPU it can see,
// which in a container can be far more than the CPUs it may use.
//
// Parameters:
//   - threads: The threads each run may use, or zero or less to leave it to
//     FFmpeg.
//
// Returns:
//   - exec: The configured copy.
func (execFFmpeg *ExecFFmpeg) WithThreads(threads int) *ExecFFmpeg {
	configured := *execFFmpeg

	configured.threads = max(threads, 0)

	return &configured
}

// WithTimeout returns a copy of the executor that gives every run the same
// deadline.
//
// Parameters:
//   - timeout: The deadline for each run, or zero or less to scale it with
//     the clip.
//
// Returns:
//   - exec: The configured copy.
func (execFFmpeg *ExecFFmpeg) WithTimeout(timeout time.Duration) *ExecFFmpeg {
	configured := *execFFmpeg

	configured.timeout = max(timeout, 0)

	return &configured
}

// deadline returns how long one run may take.
//
// Parameters:
//   - duration: Length of the clip the run renders, zero when unknown.
//
// Returns:
//   - limit: The configured deadline, otherwise the larger of minTimeout and
//     timeoutScale times the clip length.
func (execFFmpeg *ExecFFmpeg) deadline(duration time.Duration) time.Duration {
	return execFFmpeg.scaledDeadline(duration, timeoutScale)
}

// encodeDeadline returns how long one video encode may take, which depends on
// its encoder.
//
// Parameters:
//   - duration: Length of the clip the encode renders.
//   - encoder: The planned video encoder.
//
// Returns:
//   - limit: The configured deadline, otherwise the larger of minTimeout and
//     hevcTimeoutScale times the clip length for HEVC, or timeoutScale times
//     it for any other encoder.
func (execFFmpeg *ExecFFmpeg) encodeDeadline(
	duration time.Duration,
	encoder string,
) time.Duration {
	if encoder == videoCodecHEVC {
		return execFFmpeg.scaledDeadline(duration, hevcTimeoutScale)
	}

	return execFFmpeg.deadline(duration)
}

// scaledDeadline returns how long a run may take at a given multiple of its
// clip's length.
//
// Parameters:
//   - duration: Length of the clip the run renders, zero when unknown.
//   - scale: How many times the clip's length the run may take.
//
// Returns:
//   - limit: The configured deadline, otherwise the larger of minTimeout and
//     scale times the clip length.
func (execFFmpeg *ExecFFmpeg) scaledDeadline(duration time.Duration, scale int) time.Duration {
	if execFFmpeg.timeout > 0 {
		return execFFmpeg.timeout
	}

	return max(minTimeout, time.Duration(scale)*duration)
}
