// Copyright (c) 2027 - Nicholas Fedor <nick@nickfedor.com>
// SPDX-License-Identifier: AGPL-3.0-or-later

package ffmpeg

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/PapagoLabs/outtake/internal/clip"
	"github.com/PapagoLabs/outtake/internal/ffmpeg/probe"
	"github.com/PapagoLabs/outtake/internal/ffmpeg/tonemap"
	"github.com/PapagoLabs/outtake/internal/timecode"
)

// remapDecision is how an encode treats an HDR source.
type remapDecision int

// colorPlan is how an encode handles a source's color.
type colorPlan struct {
	// hdrKind is the transfer alias the tone map filter expects, empty for SDR.
	hdrKind string
	// toneMap reports that the tone map chain should run.
	toneMap bool
	// colorTags describe the output's color.
	colorTags []string
	// needsPeak reports that the PQ peak still has to be sampled.
	needsPeak bool
	// pixFmt is the pixel format the output should carry.
	pixFmt string
	// encoder is the video encoder, libx265 for kept HDR and libx264 otherwise.
	encoder string
}

const (
	// keepHDR keeps a source's HDR transfer as it is.
	keepHDR remapDecision = iota
	// toneMapSDR tone maps an HDR source down to Rec.709.
	toneMapSDR
)

const (
	// toneMappedMovFlags adds a colr atom so browsers agree on Rec.709.
	toneMappedMovFlags = "+faststart+write_colr"
	// peakSampleCap caps how long a luma-peak pass may sample.
	peakSampleCap = 8 * time.Second
	// signalstatsFilter prints lavfi.signalstats.YMAX to stderr for peak detect.
	// The 8-bit conversion comes first: NitsFromLimitedY reads an 8-bit limited
	// code, and a 10-bit YMAX above 235 would clamp to the full 10000-nit PQ peak.
	signalstatsFilter = "format=yuv420p,signalstats,metadata=mode=print"
	// signalstatsPass names the luma sampling pass in logs.
	signalstatsPass = "signalstats"
)

const (
	// nameBT709 is the name ffmpeg uses for the BT.709 primaries, matrix, and transfer alike.
	nameBT709 = "bt709"
	// primariesBT2020 is the BT.2020 primaries name ffmpeg expects.
	primariesBT2020 = "bt2020"
	// matrixBT2020NC is the BT.2020 non-constant luminance matrix.
	matrixBT2020NC = "bt2020nc"
	// transferSDRUnknown is what ffprobe reports for a stream with no transfer.
	transferSDRUnknown = "unknown"
	// pixelFormatYUV420P is the browser-safe 8-bit 4:2:0 pixel format.
	pixelFormatYUV420P = "yuv420p"
	// pixelFormatYUV420P10LE is the 10-bit 4:2:0 pixel format.
	pixelFormatYUV420P10LE = "yuv420p10le"
	// pixelFormatFlag is the FFmpeg pixel-format flag.
	pixelFormatFlag = "-pix_fmt"
	// flagColorPrimaries is the ffmpeg primaries flag, shared by every tagging path.
	flagColorPrimaries = "-color_primaries"
	// flagColorTransfer is the ffmpeg transfer flag.
	flagColorTransfer = "-color_trc"
	// flagColorSpace is the ffmpeg matrix flag.
	flagColorSpace = "-colorspace"
	// flagColorRange is the ffmpeg range flag.
	flagColorRange = "-color_range"
	// flagX264Params carries the same values in x264's own spelling.
	flagX264Params = "-x264-params"
	// flagX265Params carries the same values in x265's own spelling. FFmpeg
	// does not pass the output color flags on to libx265 for an untagged
	// input, so x265 is told directly.
	flagX265Params = "-x265-params"
	// x265LimitedRange is x265's spelling of the limited range.
	x265LimitedRange = ":range=limited"
	// x265HDR10Opt turns on x265's HDR10 quantization, which suits PQ only.
	x265HDR10Opt = ":hdr10-opt=1"
	// x265QuietLog keeps x265's own info lines out of ffmpeg's stderr.
	x265QuietLog = ":log-level=error"
	// flagRangeTV is the limited range every tag here describes.
	flagRangeTV = "tv"

	// x264PrimariesPrefix spells the primaries field, which x264 and x265
	// both call colorprim.
	x264PrimariesPrefix = "colorprim="
	// x264TransferPrefix is the transfer prefix x264 and x265 share.
	x264TransferPrefix = ":transfer="
	// x264MatrixPrefix is the matrix prefix x264 and x265 share.
	x264MatrixPrefix = ":colormatrix="
)

// remapDecisionFor maps an encode preset onto the HDR handling it needs.
//
// Parameters:
//   - preset: The encode settings, whose PreserveHDR is the clip's choice.
//
// Returns:
//   - decision: keepHDR when the clip keeps HDR, otherwise toneMapSDR.
func remapDecisionFor(preset clip.QualityPreset) remapDecision {
	if preset.PreserveHDR {
		return keepHDR
	}

	return toneMapSDR
}

// hdrColorArgs tags an HEVC encode with the HDR transfer it actually carries.
//
// PQ also gets x265's HDR10 quantization. HLG gets none, because it carries no
// HDR10 metadata.
//
// Parameters:
//   - kind: Transfer alias, clip.TransferPQAlias or clip.TransferHLGAlias.
//
// Returns:
//   - args: ffmpeg color and x265-params flags.
func hdrColorArgs(kind string) []string {
	transfer := clip.TransferPQ
	hdr10Opt := x265HDR10Opt

	if kind == clip.TransferHLGAlias {
		transfer = clip.TransferHLG
		hdr10Opt = ""
	}

	return []string{
		flagColorPrimaries, primariesBT2020,
		flagColorTransfer, transfer,
		flagColorSpace, matrixBT2020NC,
		flagColorRange, flagRangeTV,
		flagX265Params, x264PrimariesPrefix + primariesBT2020 +
			x264TransferPrefix + transfer +
			x264MatrixPrefix + matrixBT2020NC +
			x265LimitedRange + hdr10Opt + x265QuietLog,
	}
}

// toneMappedColorArgs tags a tone mapped video as BT.709 limited range, the
// standard for SDR video, which upload sites and editors expect.
//
// Returns:
//   - args: ffmpeg color and x264-params flags.
func toneMappedColorArgs() []string {
	return []string{
		flagColorPrimaries, nameBT709,
		flagColorTransfer, tonemap.TransferBT709,
		flagColorSpace, nameBT709,
		flagColorRange, flagRangeTV,
		flagX264Params, "colorprim=" + nameBT709 + ":transfer=" + tonemap.TransferBT709 +
			":colormatrix=" + nameBT709,
	}
}

// sdrColorArgs tags a passthrough of an SDR source with the transfer it carries.
//
// Parameters:
//   - transfer: ffprobe's color_transfer for the source.
//
// Returns:
//   - args: ffmpeg color and x264-params flags, empty when the transfer is unknown.
func sdrColorArgs(transfer string) []string {
	name := strings.ToLower(strings.TrimSpace(transfer))
	if name == "" || name == transferSDRUnknown {
		return nil
	}

	return []string{
		flagColorPrimaries, nameBT709,
		flagColorTransfer, name,
		flagColorSpace, nameBT709,
		flagColorRange, flagRangeTV,
		flagX264Params, x264PrimariesPrefix + nameBT709 +
			x264TransferPrefix + name +
			x264MatrixPrefix + nameBT709,
	}
}

// decideColor maps a source's transfer onto an encode's color handling and the
// encoder that carries it.
//
// Kept HDR is encoded as HEVC Main 10, which browsers, editors, and upload
// sites take as HDR. Everything else stays 8-bit H.264.
//
// Parameters:
//   - transfer: ffprobe's color transfer, empty for SDR.
//   - remap: Why an HDR source is being handled at all.
//
// Returns:
//   - plan: What the encode should do.
func decideColor(transfer string, remap remapDecision) colorPlan {
	if !clip.IsHDRTransfer(transfer) {
		return colorPlan{
			colorTags: sdrColorArgs(transfer),
			pixFmt:    pixelFormatYUV420P,
			encoder:   videoCodecH264,
		}
	}

	kind := clip.TransferPQAlias
	if clip.IsHLGTransfer(transfer) {
		kind = clip.TransferHLGAlias
	}

	// A remapped encode outputs Rec.709 whatever it was given, so it is tagged
	// Rec.709. A PQ peak still has to be sampled to scale the tone map; HLG
	// carries a nominal peak and needs no sample.
	if remap == toneMapSDR {
		return colorPlan{
			hdrKind:   kind,
			toneMap:   true,
			colorTags: toneMappedColorArgs(),
			needsPeak: kind == clip.TransferPQAlias,
			pixFmt:    pixelFormatYUV420P,
			encoder:   videoCodecH264,
		}
	}

	return colorPlan{
		hdrKind:   kind,
		colorTags: hdrColorArgs(kind),
		pixFmt:    pixelFormatYUV420P10LE,
		encoder:   videoCodecHEVC,
	}
}

// resolveColor decides how an encode handles the source's color.
//
// A source that cannot be probed is refused. It may be HDR, and encoding it
// without knowing would publish a file with the wrong colors.
//
// Parameters:
//   - ctx: Cancellation and deadline for probe and luma sampling.
//   - req: Encode request to update in place.
//
// Returns:
//   - err: Non-nil when the source cannot be probed.
func (execFFmpeg *ExecFFmpeg) resolveColor(ctx context.Context, req *videoEncodeRequest) error {
	info, err := execFFmpeg.Probe(ctx, req.input)
	if err != nil {
		return fmt.Errorf("probe source: %w", err)
	}

	transfer := ""
	if clip.IsHDRTransfer(info.ColorTransfer) {
		transfer = info.ColorTransfer
	}

	plan := decideColor(transfer, remapDecisionFor(req.preset))

	req.hdrKind = plan.hdrKind
	req.toneMap = plan.toneMap
	req.colorTags = plan.colorTags
	req.pixFmt = plan.pixFmt
	req.encoder = plan.encoder

	if plan.toneMap {
		req.tonePeak = execFFmpeg.tonePeak(ctx, req.input, plan.hdrKind, req.start, req.duration)
	}

	return nil
}

// sdrToneMap returns the chain that brings an HDR source down to Rec.709.
//
// It serves stills and GIFs, which cannot carry HDR. An SDR source needs none.
// A source that cannot be probed is refused.
//
// Parameters:
//   - ctx: Cancellation and deadline for the probe and luma sampling.
//   - input: Absolute source media path.
//   - start: Seek offset into the source.
//   - duration: Length of the export window.
//
// Returns:
//   - filter: The tone map chain, ending in 8-bit yuv420p, or empty.
//   - err: Non-nil when the source cannot be probed.
func (execFFmpeg *ExecFFmpeg) sdrToneMap(
	ctx context.Context,
	input string,
	start, duration time.Duration,
) (string, error) {
	info, err := execFFmpeg.Probe(ctx, input)
	if err != nil {
		return "", fmt.Errorf("probe source: %w", err)
	}

	plan := decideColor(info.ColorTransfer, toneMapSDR)
	if !plan.toneMap {
		return "", nil
	}

	return tonemap.ToneMapFilter(
		plan.hdrKind,
		execFFmpeg.tonePeak(ctx, input, plan.hdrKind, start, duration),
		tonemap.TransferSRGB,
	), nil
}

// tonePeak returns the peak an HDR tone map scales against.
//
// HLG carries a nominal peak. PQ takes the source's MaxCLL or mastering peak,
// and is sampled from the window when the source carries neither.
//
// Parameters:
//   - ctx: Cancellation and deadline for luma sampling.
//   - input: Source media path.
//   - hdrKind: Transfer alias the tone map expects.
//   - start: Seek offset into the source.
//   - duration: Length of the window.
//
// Returns:
//   - peak: The tone map peak.
func (execFFmpeg *ExecFFmpeg) tonePeak(
	ctx context.Context,
	input, hdrKind string,
	start, duration time.Duration,
) float64 {
	if hdrKind != clip.TransferPQAlias {
		return tonemap.DefaultWebSafePeak
	}

	// The source's own HDR10 metadata gives one peak for the whole title, so
	// clips cut from the same title share their exposure. Sampling the window
	// is the fallback for a source that carries none.
	info, err := execFFmpeg.Probe(ctx, input)
	if nits, known := info.PeakNits(); err == nil && known {
		return tonemap.PeakFromNits(nits)
	}

	ymax, ok := execFFmpeg.signalstatsYMax(ctx, input, start, duration)
	if !ok {
		// Tone map against the nominal peak rather than abandoning the map. The
		// output is tagged Rec.709, so leaving the source's HDR pixels in place
		// would ship them mislabelled.
		return tonemap.DefaultWebSafePeak
	}

	return tonemap.PeakFromNits(tonemap.NitsFromLimitedY(ymax))
}

// signalstatsYMax samples luma on a short window of the clip.
//
// Parameters:
//   - ctx: Cancellation and deadline for the ffmpeg pass.
//   - input: Source media path.
//   - start: Seek offset into the source.
//   - duration: Length of the clip; capped at peakSampleCap.
//
// Returns:
//   - ymax: Highest limited-range luma code observed.
//   - ok: True when the pass finished cleanly and at least one YMAX value was
//     parsed.
func (execFFmpeg *ExecFFmpeg) signalstatsYMax(
	ctx context.Context,
	input string,
	start, duration time.Duration,
) (float64, bool) {
	cleanInput, err := mediaPath(input)
	if err != nil {
		return 0, false
	}

	window := peakSampleSeconds(duration)
	key, _ := probe.KeyFor(cleanInput)

	if cached, found := key.CachedPeak(start, window); found {
		return cached, true
	}

	args := []string{
		execFFmpeg.ffmpegPath,
		ssFlag, timecode.FromDuration(start).FormatSeconds(),
		inputFlag, cleanInput,
		durationFlag, timecode.FromDuration(window).FormatSeconds(),
		anFlag,
		videoFilterFlag, signalstatsFilter,
		"-f", "null",
		"-",
	}

	stderr, runErr := execFFmpeg.runStderr(ctx, signalstatsPass, args...)
	if runErr != nil {
		// A pass that errored, a timeout most of all, can have emitted a YMAX
		// from a partial sample, which would understate the peak and mis-scale
		// the tone map. The caller falls back to the nominal peak instead.
		return 0, false
	}

	ymax, ok := tonemap.ParseSignalstatsYMax(stderr)

	// A pass that produced no luma is not necessarily a source with no
	// highlights, so only a parsed sample is cached.
	if ok {
		probe.StorePeak(cleanInput, key, start, window, ymax)
	}

	return ymax, ok
}

// peakSampleSeconds returns how long signalstats samples the source.
//
// Parameters:
//   - duration: Requested clip duration.
//
// Returns:
//   - capped: The sampling window, capped at peakSampleCap.
func peakSampleSeconds(duration time.Duration) time.Duration {
	if duration <= 0 || duration > peakSampleCap {
		return peakSampleCap
	}

	return duration
}
