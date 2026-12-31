package ffmpeg

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/log"
)

// TranscodeOptions contains all parameters for a transcoding operation.
type TranscodeOptions struct {
	Command          string
	Format           string
	FilePath         string
	SourceCodec      string
	BitRate          int
	SampleRate       int
	Channels         int
	BitDepth         int
	Offset           int
	Duration         float32
	SpatialStartSec  float64
	SpatialSkipHead  bool
	SpatialSeqOffset uint32
}

type AudioProbeResult struct {
	Codec      string `json:"codec"`
	Profile    string `json:"profile,omitempty"`
	BitRate    int    `json:"bitRate"`
	SampleRate int    `json:"sampleRate"`
	BitDepth   int    `json:"bitDepth"`
	Channels   int    `json:"channels"`
}

type MediaProbeResult struct {
	Duration   time.Duration
	BitRate    int
	SampleRate int
	BitDepth   int
	Channels   int
	Codec      string
	VideoCodec string
	Width      int
	Height     int
	HasPicture bool
	Tags       map[string][]string
}

type FFmpeg interface {
	Transcode(ctx context.Context, opts TranscodeOptions) (io.ReadCloser, error)
	ExtractImage(ctx context.Context, path string) (io.ReadCloser, error)
	ExtractVideoFrame(ctx context.Context, path string, duration float32) (io.ReadCloser, error)
	ConvertAnimatedImage(ctx context.Context, reader io.Reader, maxSize int, quality int) (io.ReadCloser, error)
	ProbeAudioStream(ctx context.Context, filePath string) (*AudioProbeResult, error)
	ProbeMedia(ctx context.Context, filePath string) (*MediaProbeResult, error)
	CmdPath() (string, error)
	IsAvailable() bool
	IsProbeAvailable() bool
	Version(ctx context.Context) string
}

func New() FFmpeg {
	return &ffmpeg{}
}

// ErrAnimatedWebPUnsupported is returned by ConvertAnimatedImage when the
// ffmpeg binary lacks the libwebp_anim encoder. Callers can use errors.Is to
// detect this specific case and fall back to static resize.
var ErrAnimatedWebPUnsupported = errors.New("ffmpeg lacks libwebp_anim encoder — install an ffmpeg build with libwebp")

const (
	extractImageCmd     = "ffmpeg -i %s -map 0:v -map -0:V -vcodec copy -f image2pipe -"
	probeAudioStreamCmd = "ffprobe -v error -select_streams a:0 -print_format json -show_streams -show_format %s"
	probeMediaCmd       = "ffprobe -v error -print_format json -show_streams -show_format %s"
)

type ffmpeg struct{}

func (e *ffmpeg) Transcode(ctx context.Context, opts TranscodeOptions) (io.ReadCloser, error) {
	if _, err := ffmpegCmd(); err != nil {
		return nil, err
	}
	if err := fileExists(opts.FilePath); err != nil {
		return nil, err
	}
	if shouldUseSpatialMPV(opts) {
		return e.transcodeSpatialWithMPV(ctx, opts)
	}
	var args []string
	if isDefaultCommand(opts.Format, opts.Command) {
		args = buildDynamicArgs(opts)
	} else {
		args = buildTemplateArgs(opts)
	}
	out, err := e.start(ctx, args)
	if err != nil {
		return nil, err
	}
	return patchPipedHeader(out, opts.Duration-float32(opts.Offset)), nil
}

func (e *ffmpeg) ConvertAnimatedImage(ctx context.Context, reader io.Reader, maxSize int, quality int) (io.ReadCloser, error) {
	cmdPath, err := ffmpegCmd()
	if err != nil {
		return nil, err
	}
	if !animWebP.has(ctx, cmdPath, "libwebp_anim") {
		return nil, ErrAnimatedWebPUnsupported
	}

	args := []string{cmdPath, "-i", "pipe:0"}
	if maxSize > 0 {
		vf := fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease", maxSize, maxSize)
		args = append(args, "-vf", vf)
	}
	args = append(args, "-loop", "0", "-c:v", "libwebp_anim",
		"-quality", strconv.Itoa(quality), "-f", "webp", "-")

	return e.start(ctx, args, reader)
}

// parseEncodersOutput scans the stdout of `ffmpeg -encoders` for a whole-word
// match of encoder name. The output has rows like " V....D libwebp_anim  ..."
// where the name is the 2nd whitespace-separated field.
func parseEncodersOutput(out []byte, name string) bool {
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == name {
			return true
		}
	}
	return false
}

func (e *ffmpeg) ExtractImage(ctx context.Context, path string) (io.ReadCloser, error) {
	if _, err := ffmpegCmd(); err != nil {
		return nil, err
	}
	if err := fileExists(path); err != nil {
		return nil, err
	}
	args := createFFmpegCommand(extractImageCmd, path, 0, 0)
	return e.start(ctx, args)
}

func (e *ffmpeg) ExtractVideoFrame(ctx context.Context, path string, duration float32) (io.ReadCloser, error) {
	cmdPath, err := ffmpegCmd()
	if err != nil {
		return nil, err
	}
	if err := fileExists(path); err != nil {
		return nil, err
	}
	if duration <= 0 {
		if p, err := e.ProbeMedia(ctx, path); err == nil {
			duration = float32(p.Duration.Seconds())
		}
	}
	var seek float64
	if duration > 2 {
		seek = float64(duration) * (0.15 + rand.Float64()*0.65) // #nosec G404
	} else if duration > 0 {
		seek = float64(duration) * 0.5
	}
	args := []string{cmdPath}
	if seek > 0 {
		args = append(args, "-ss", strconv.FormatFloat(seek, 'f', 2, 64))
	}
	args = append(args,
		"-i", path,
		"-map", "0:V:0",
		"-vf", "scale='min(1920,iw)':'min(1920,ih)':force_original_aspect_ratio=decrease",
		"-frames:v", "1",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-q:v", "2",
		"-",
	)
	return e.start(ctx, args)
}

func fileExists(path string) error {
	s, err := os.Stat(path)
	if err != nil {
		return err
	}
	if s.IsDir() {
		return fmt.Errorf("'%s' is a directory", path)
	}
	return nil
}

func (e *ffmpeg) ProbeAudioStream(ctx context.Context, filePath string) (*AudioProbeResult, error) {
	if _, err := ffmpegCmd(); err != nil {
		return nil, err
	}
	if err := fileExists(filePath); err != nil {
		return nil, &ProbeError{Path: filePath, Reason: fileAccessReason(err),
			NotFound: errors.Is(err, fs.ErrNotExist), err: err}
	}
	args := createFFmpegCommand(probeAudioStreamCmd, filePath, 0, 0)
	log.Trace(ctx, "Executing ffprobe command", "args", args)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) // #nosec
	output, err := cmd.Output()
	if err != nil {
		return nil, &ProbeError{Path: filePath, Reason: probeClientReason(err, filePath), err: err}
	}
	result, err := parseProbeOutput(output)
	if err != nil {
		return nil, &ProbeError{Path: filePath, Reason: err.Error(), err: err}
	}
	return result, nil
}

// ProbeError reports an ffprobe failure. Reason is a path-free message safe to
// expose to clients; the wrapped cause carries the full detail for logging.
// NotFound marks the media file itself as missing — a launch failure of a
// deleted ffprobe binary also wraps fs.ErrNotExist, so callers must not infer
// it from the error chain.
type ProbeError struct {
	Path     string
	Reason   string
	NotFound bool
	err      error
}

func (e *ProbeError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("probe failed on %q: %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("probe failed on %q: %s", e.Path, probeDetail(e.err))
}

// Unwrap exposes the underlying cause to errors.Is. Use NotFound, not fs.ErrNotExist, to detect a missing file.
func (e *ProbeError) Unwrap() error { return e.err }

// SafeReason returns the path-free reason, safe to send to clients.
func (e *ProbeError) SafeReason() string { return e.Reason }

// fileAccessReason maps a stat failure to a clear, path-free reason, so a moved
// or unreadable file reads as "file not found" rather than a raw ffprobe message.
func fileAccessReason(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "file not found"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	default:
		return "file not accessible"
	}
}

// probeDetail returns the full diagnostic for logging (may contain paths):
// ffprobe's stderr when present, otherwise the raw error text.
func probeDetail(err error) string {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && len(exitErr.Stderr) > 0 {
		return strings.TrimSpace(string(exitErr.Stderr))
	}
	return err.Error()
}

// probeClientReason returns a path-free reason for an ffprobe execution failure:
// ffprobe's stderr with the file path stripped, or a generic reason when ffprobe
// couldn't run at all (its launch error may embed the binary path).
func probeClientReason(err error, path string) string {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok || len(exitErr.Stderr) == 0 {
		return "could not read file"
	}
	return strings.TrimSpace(strings.ReplaceAll(string(exitErr.Stderr), path, "the file"))
}

type probeOutput struct {
	Streams []probeStream `json:"streams"`
	Format  probeFormat   `json:"format"`
}

type probeFormat struct {
	BitRate  string            `json:"bit_rate"`
	Duration string            `json:"duration"`
	Tags     map[string]string `json:"tags"`
}

type probeDisposition struct {
	AttachedPic int `json:"attached_pic"`
}

type probeStream struct {
	CodecName        string            `json:"codec_name"`
	CodecType        string            `json:"codec_type"`
	CodecTagString   string            `json:"codec_tag_string"`
	Profile          string            `json:"profile"`
	SampleRate       string            `json:"sample_rate"`
	BitRate          string            `json:"bit_rate"`
	Channels         int               `json:"channels"`
	BitsPerSample    int               `json:"bits_per_sample"`
	BitsPerRawSample string            `json:"bits_per_raw_sample"`
	Width            int               `json:"width"`
	Height           int               `json:"height"`
	Duration         string            `json:"duration"`
	Disposition      probeDisposition  `json:"disposition"`
	Tags             map[string]string `json:"tags"`
}

func (e *ffmpeg) ProbeMedia(ctx context.Context, filePath string) (*MediaProbeResult, error) {
	if _, err := ffmpegCmd(); err != nil {
		return nil, err
	}
	if err := fileExists(filePath); err != nil {
		return nil, &ProbeError{Path: filePath, Reason: fileAccessReason(err),
			NotFound: errors.Is(err, fs.ErrNotExist), err: err}
	}
	args := createFFmpegCommand(probeMediaCmd, filePath, 0, 0)
	log.Trace(ctx, "Executing ffprobe command", "args", args)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) // #nosec
	output, err := cmd.Output()
	if err != nil {
		return nil, &ProbeError{Path: filePath, Reason: probeClientReason(err, filePath), err: err}
	}
	result, err := parseMediaProbeOutput(output)
	if err != nil {
		return nil, &ProbeError{Path: filePath, Reason: err.Error(), err: err}
	}
	return result, nil
}

func isImageCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "mjpeg", "png", "bmp", "webp", "gif", "tiff":
		return true
	}
	return false
}

func parseMediaProbeOutput(data []byte) (*MediaProbeResult, error) {
	var output probeOutput
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, fmt.Errorf("parsing ffprobe output: %w", err)
	}

	res := &MediaProbeResult{
		Tags: make(map[string][]string, len(output.Format.Tags)),
	}
	for k, v := range output.Format.Tags {
		if v != "" {
			res.Tags[strings.ToLower(k)] = []string{v}
		}
	}
	if output.Format.Duration != "" {
		if secs, err := strconv.ParseFloat(output.Format.Duration, 64); err == nil && secs > 0 {
			res.Duration = time.Duration(secs * float64(time.Second))
		}
	}

	var bestAudio *probeStream
	var bestAudioBitRate int
	for i := range output.Streams {
		s := &output.Streams[i]
		if res.Duration == 0 && s.Duration != "" {
			if secs, err := strconv.ParseFloat(s.Duration, 64); err == nil && secs > 0 {
				res.Duration = time.Duration(secs * float64(time.Second))
			}
		}
		switch s.CodecType {
		case "video":
			if s.Disposition.AttachedPic == 1 || isImageCodec(s.CodecName) {
				res.HasPicture = true
			} else if res.VideoCodec == "" {
				res.VideoCodec = s.CodecName
				res.Width = s.Width
				res.Height = s.Height
			}
		case "audio":
			bps, _ := strconv.Atoi(s.BitRate)
			kbps := bps / 1000
			if bestAudio == nil || s.Channels > bestAudio.Channels || (s.Channels == bestAudio.Channels && kbps > bestAudioBitRate) {
				bestAudio = s
				bestAudioBitRate = kbps
			}
		}
	}

	if bestAudio != nil {
		res.Codec = resolveProbedAudioCodec(bestAudio.CodecName, bestAudio.CodecTagString)
		if strings.EqualFold(res.Codec, "eac3") {
			prof := strings.ToLower(bestAudio.Profile)
			if strings.Contains(prof, "atmos") || strings.Contains(prof, "joc") {
				res.Codec = "eac3joc"
			}
		}
		res.Channels = bestAudio.Channels
		res.BitRate = bestAudioBitRate
		bitDepth := bestAudio.BitsPerSample
		if bitDepth == 0 && bestAudio.BitsPerRawSample != "" {
			bitDepth, _ = strconv.Atoi(bestAudio.BitsPerRawSample)
		}
		res.BitDepth = bitDepth
		if bestAudio.SampleRate != "" {
			res.SampleRate, _ = strconv.Atoi(bestAudio.SampleRate)
		}
	} else {
		res.Codec = res.VideoCodec
	}

	if res.BitRate == 0 && output.Format.BitRate != "" {
		bps, _ := strconv.Atoi(output.Format.BitRate)
		res.BitRate = bps / 1000
	}

	return res, nil
}

func parseProbeOutput(data []byte) (*AudioProbeResult, error) {
	var output probeOutput
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, fmt.Errorf("parsing ffprobe output: %w", err)
	}

	for _, s := range output.Streams {
		if s.CodecType != "audio" {
			continue
		}
		bitDepth := s.BitsPerSample
		if bitDepth == 0 && s.BitsPerRawSample != "" {
			bitDepth, _ = strconv.Atoi(s.BitsPerRawSample)
		}
		result := &AudioProbeResult{
			Codec:    resolveProbedAudioCodec(s.CodecName, s.CodecTagString),
			Channels: s.Channels,
			BitDepth: bitDepth,
		}

		// Profile: "unknown" → empty
		if s.Profile != "" && !strings.EqualFold(s.Profile, "unknown") {
			result.Profile = s.Profile
		}

		// Sample rate: string → int
		if s.SampleRate != "" {
			result.SampleRate, _ = strconv.Atoi(s.SampleRate)
		}

		// Bit rate: bps string → kbps int
		if s.BitRate != "" {
			bps, _ := strconv.Atoi(s.BitRate)
			result.BitRate = bps / 1000
		}

		// Fallback to format-level bit_rate (needed for FLAC, Opus, etc.)
		if result.BitRate == 0 && output.Format.BitRate != "" {
			bps, _ := strconv.Atoi(output.Format.BitRate)
			result.BitRate = bps / 1000
		}

		return result, nil
	}

	return nil, errors.New("no audio stream found in ffprobe output")
}

func (e *ffmpeg) CmdPath() (string, error) {
	return ffmpegCmd()
}

func (e *ffmpeg) IsAvailable() bool {
	_, err := ffmpegCmd()
	return err == nil
}

func (e *ffmpeg) IsProbeAvailable() bool {
	if _, err := ffmpegCmd(); err != nil {
		return false
	}
	probeOnce.Do(func() {
		probePath := ffprobePath(ffmpegPath)
		if _, err := exec.LookPath(probePath); err == nil {
			probeAvail = true
		}
	})
	return probeAvail
}

// Version executes ffmpeg -version and extracts the version from the output.
// Sample output: ffmpeg version 6.0 Copyright (c) 2000-2023 the FFmpeg developers
func (e *ffmpeg) Version(ctx context.Context) string {
	cmd, err := ffmpegCmd()
	if err != nil {
		return "N/A"
	}
	out, err := exec.CommandContext(ctx, cmd, "-version").CombinedOutput() // #nosec
	if err != nil {
		return "N/A"
	}
	parts := strings.Split(string(out), " ")
	if len(parts) < 3 {
		return "N/A"
	}
	return parts[2]
}

func (e *ffmpeg) start(ctx context.Context, args []string, input ...io.Reader) (io.ReadCloser, error) {
	log.Trace(ctx, "Executing ffmpeg command", "cmd", args)
	j := &ffCmd{args: args}
	if len(input) > 0 {
		j.input = input[0]
	}
	j.PipeReader, j.out = io.Pipe()
	err := j.start(ctx)
	if err != nil {
		return nil, err
	}
	go j.wait()
	return j, nil
}

type ffCmd struct {
	*io.PipeReader
	out    *io.PipeWriter
	args   []string
	cmd    *exec.Cmd
	input  io.Reader // optional stdin source
	stderr *bytes.Buffer
}

func (j *ffCmd) start(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, j.args[0], j.args[1:]...) // #nosec
	cmd.Stdout = j.out
	if j.input != nil {
		cmd.Stdin = j.input
	}
	j.stderr = &bytes.Buffer{}
	stderrWriter := &limitedWriter{buf: j.stderr, limit: 4096}
	if log.IsGreaterOrEqualTo(log.LevelTrace) {
		cmd.Stderr = io.MultiWriter(os.Stderr, stderrWriter)
	} else {
		cmd.Stderr = stderrWriter
	}
	j.cmd = cmd

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting cmd: %w", err)
	}
	return nil
}

func (j *ffCmd) wait() {
	if err := j.cmd.Wait(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			errMsg := fmt.Sprintf("%s exited with non-zero status code: %d", j.args[0], exitErr.ExitCode())
			if stderrOutput := strings.TrimSpace(j.stderr.String()); stderrOutput != "" {
				errMsg += ": " + stderrOutput
			}
			_ = j.out.CloseWithError(errors.New(errMsg))
		} else {
			_ = j.out.CloseWithError(fmt.Errorf("waiting %s cmd: %w", j.args[0], err))
		}
		return
	}
	_ = j.out.Close()
}

// limitedWriter wraps a bytes.Buffer and stops writing once the limit is reached.
// Writes that would exceed the limit are silently discarded to prevent unbounded memory usage.
type limitedWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	n := len(p)
	remaining := w.limit - w.buf.Len()
	if remaining <= 0 {
		return n, nil // Discard but report success to avoid breaking the writer
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	w.buf.Write(p)
	return n, nil // Always report full write to avoid ErrShortWrite from io.MultiWriter
}

// defaultCommands is used to detect whether a user has customized their transcoding command.
var defaultCommands = func() map[string]string {
	m := make(map[string]string, len(consts.DefaultTranscodings))
	for _, t := range consts.DefaultTranscodings {
		m[t.TargetFormat] = t.Command
	}
	return m
}()

// isDefaultCommand returns true if the command matches the known default for this format.
func isDefaultCommand(format, command string) bool {
	return defaultCommands[format] == command
}

// buildDynamicArgs programmatically constructs ffmpeg arguments for known formats,
// including all transcoding parameters (bitrate, sample rate, channels).
func buildDynamicArgs(opts TranscodeOptions) []string {
	cmdPath, _ := ffmpegCmd()
	args := []string{cmdPath}

	if opts.Offset > 0 {
		args = append(args, "-ss", strconv.Itoa(opts.Offset))
	}

	args = append(args, "-i", opts.FilePath)
	args = append(args, "-map", "0:a:0")

	// Preserve source tags. -map_metadata 0 copies format-level tags (MP3/FLAC);
	// -map_metadata 0:s:a:0 copies tags from the first audio stream (OPUS/OGG).
	// Both are needed because the two source families store tags at different
	// levels. Targeting the audio stream explicitly (s:a:0 rather than s:0) avoids
	// pulling metadata from an embedded cover-art/video stream at index 0. Note:
	// adts (AAC) output cannot hold tags, so these are a no-op there.
	args = append(args, "-map_metadata", "0", "-map_metadata", "0:s:a:0")

	enc := EncoderFor(opts.Format)
	if enc.codec != "" {
		args = append(args, "-c:a", enc.codec)
	}

	if opts.BitRate > 0 {
		args = append(args, "-b:a", strconv.Itoa(opts.BitRate)+"k")
	}
	args = injectDynamicAudioFlags(args, opts)

	args = append(args, "-v", "0")

	if enc.muxer != "" {
		args = append(args, "-f", enc.muxer)
	}

	args = append(args, "-")
	return args
}

// buildTemplateArgs handles user-customized command templates, with dynamic injection
// of sample rate, channels, and bit depth when requested by the transcode decision.
// Values in opts have already been clamped to encoder limits by the transcode
// decision, so injecting them unconditionally is safe —
// ffmpeg honors the last occurrence of a duplicate flag.
func buildTemplateArgs(opts TranscodeOptions) []string {
	args := createFFmpegCommand(opts.Command, opts.FilePath, opts.BitRate, opts.Offset)
	return injectDynamicAudioFlags(args, opts)
}

// injectDynamicAudioFlags appends -ar, -ac, and -sample_fmt flags based on opts.
// Only passes -sample_fmt for lossless output formats where bit depth matters:
// lossy codecs (mp3, aac, opus) handle sample format conversion internally, and
// passing interleaved formats like "s16" causes silent failures.
func injectDynamicAudioFlags(args []string, opts TranscodeOptions) []string {
	if opts.SampleRate > 0 {
		args = injectBeforeOutput(args, "-ar", strconv.Itoa(opts.SampleRate))
	}
	if opts.Channels > 0 {
		args = injectBeforeOutput(args, "-ac", strconv.Itoa(opts.Channels))
	}
	if opts.BitDepth >= 16 && EncoderFor(opts.Format).lossless {
		args = injectBeforeOutput(args, "-sample_fmt", bitDepthToSampleFmt(opts.BitDepth))
	}
	return args
}

// injectBeforeOutput inserts a flag and value before the trailing "-" (stdout output).
func injectBeforeOutput(args []string, flag, value string) []string {
	if len(args) > 0 && args[len(args)-1] == "-" {
		result := make([]string, 0, len(args)+2)
		result = append(result, args[:len(args)-1]...)
		result = append(result, flag, value, "-")
		return result
	}
	return append(args, flag, value)
}

// bitDepthToSampleFmt converts a bit depth value to the ffmpeg sample_fmt string.
// FLAC only supports s16 and s32; for 24-bit sources, s32 is the correct format
// (ffmpeg packs 24-bit samples into 32-bit containers).
func bitDepthToSampleFmt(bitDepth int) string {
	switch bitDepth {
	case 16:
		return "s16"
	case 32:
		return "s32"
	default:
		// 24-bit and other depths: use s32 (the next valid container size)
		return "s32"
	}
}

// createFFmpegCommand expects path to always be an absolute path
func createFFmpegCommand(cmd, path string, maxBitRate, offset int) []string {
	var args []string
	for _, s := range fixCmd(cmd) {
		if strings.Contains(s, "%s") {
			if offset > 0 && !strings.Contains(cmd, "%t") {
				// Pre-input seeking: ffmpeg seeks at the demuxer level (fast)
				// instead of decoding all frames up to the offset (slow).
				insertAt := len(args)
				for i, arg := range slices.Backward(args) {
					if arg == "-i" {
						insertAt = i
						break
					}
				}
				args = slices.Insert(args, insertAt, "-ss", strconv.Itoa(offset))
			}
			s = strings.ReplaceAll(s, "%s", path)
			args = append(args, s)
		} else {
			s = strings.ReplaceAll(s, "%t", strconv.Itoa(offset))
			s = strings.ReplaceAll(s, "%b", strconv.Itoa(maxBitRate))
			args = append(args, s)
		}
	}
	return args
}

func fixCmd(cmd string) []string {
	split := strings.Fields(cmd)
	cmdPath, _ := ffmpegCmd()
	for i, s := range split {
		if s == "ffmpeg" || s == "ffmpeg.exe" {
			split[i] = cmdPath
		}
		if s == "ffprobe" || s == "ffprobe.exe" {
			split[i] = ffprobePath(cmdPath)
		}
	}
	return split
}

// ffprobePath derives the ffprobe binary path from the resolved ffmpeg path.
func ffprobePath(ffmpegCmd string) string {
	dir := filepath.Dir(ffmpegCmd)
	base := filepath.Base(ffmpegCmd)
	return filepath.Join(dir, strings.Replace(base, "ffmpeg", "ffprobe", 1))
}

func ffmpegCmd() (string, error) {
	ffOnce.Do(func() {
		if conf.Server().FFmpegPath != "" {
			ffmpegPath = conf.Server().FFmpegPath
			ffmpegPath, ffmpegErr = exec.LookPath(ffmpegPath)
		} else {
			ffmpegPath, ffmpegErr = exec.LookPath("ffmpeg")
			if errors.Is(ffmpegErr, exec.ErrDot) {
				log.Trace("ffmpeg found in current folder '.'")
				ffmpegPath, ffmpegErr = exec.LookPath("./ffmpeg")
			}
		}
		if ffmpegErr == nil {
			log.Info("Found ffmpeg", "path", ffmpegPath)
			return
		}
	})
	return ffmpegPath, ffmpegErr
}

type encoderProbeState uint8

const (
	encoderProbeUnknown encoderProbeState = iota
	encoderProbeAvailable
	encoderProbeUnavailable
)

type encoderProbe struct {
	mu    sync.Mutex
	state encoderProbeState
}

func (p *encoderProbe) has(ctx context.Context, cmdPath, encoder string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch p.state {
	case encoderProbeAvailable:
		return true
	case encoderProbeUnavailable:
		return false
	case encoderProbeUnknown:
	}

	// Detached so a cancelled request does not abort a probe that later callers would rerun.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cmdPath, "-hide_banner", "-encoders").Output() // #nosec
	if err != nil {
		log.Warn(ctx, "Could not probe ffmpeg encoders; will retry on next animated cover", err)
		return false
	}

	if parseEncodersOutput(out, encoder) {
		p.state = encoderProbeAvailable
		return true
	}

	p.state = encoderProbeUnavailable
	log.Warn(ctx, "ffmpeg has no libwebp_anim encoder; animated covers will be served as static images",
		"path", cmdPath, "hint", "install ffmpeg built with libwebp (e.g. `brew install ffmpeg@7`)")
	return false
}

func resolveProbedAudioCodec(codecName, codecTag string) string {
	c := strings.TrimSpace(codecName)
	if c == "" || strings.EqualFold(c, "unknown") || strings.EqualFold(c, "none") {
		switch strings.ToLower(strings.TrimSpace(codecTag)) {
		case "ac-4", "ac4":
			return "ac4"
		case "ec-3", "eac3":
			return "eac3"
		case "ac-3", "ac3":
			return "ac3"
		}
	}
	return c
}

func isSpatialCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ac3", "ac-3", "eac3", "eac3joc", "ec3", "ec-3", "e-ac3", "e-ac-3", "eac-3", "ac4", "ac-4":
		return true
	}
	return false
}

func isAC4Codec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ac4", "ac-4":
		return true
	}
	return false
}

func IsSpatialCodec(codec string) bool {
	return isSpatialCodec(codec)
}

func IsSpatialMPVAvailable() bool {
	if !conf.Server().Transcoding.SpatialEnabled || strings.TrimSpace(conf.Server().MPVPath) == "" {
		return false
	}
	_, err := mpvCmd()
	return err == nil
}

func shouldUseSpatialMPV(opts TranscodeOptions) bool {
	if !strings.EqualFold(opts.Format, "aac") || !isSpatialCodec(opts.SourceCodec) {
		return false
	}
	return IsSpatialMPVAvailable()
}

func mpvCmd() (string, error) {
	mpvOnce.Do(func() {
		if p := strings.TrimSpace(conf.Server().MPVPath); p != "" {
			mpvPath, mpvErr = exec.LookPath(p)
		} else {
			mpvErr = errors.New("MPVPath is not configured")
		}
		if mpvErr == nil {
			log.Info("Found mpv for spatial transcoding", "path", mpvPath)
		}
	})
	return mpvPath, mpvErr
}

func resolveSpatialHRTFPath(mPath, configured string) string {
	hrtf := strings.TrimSpace(configured)
	if hrtf == "" || filepath.IsAbs(hrtf) {
		return hrtf
	}
	mpvDir := filepath.Dir(mPath)
	for _, candidate := range []string{
		filepath.Join(mpvDir, hrtf),
		filepath.Join(mpvDir, "hrtf", hrtf),
	} {
		if err := fileExists(candidate); err == nil {
			return candidate
		}
	}
	return hrtf
}

const (
	spatialPCMSampleRate    = 48000
	spatialPCMBytesPerFrame = 8
	spatialCrossfadeFrames  = 240
)

type spatialSegment struct {
	startSec float64
	durSec   float64
	isLast   bool
}

func resolveSpatialWorkers() int {
	w := conf.Server().Transcoding.SpatialWorkers
	if w <= 1 {
		return 1
	}
	if maxW := max(runtime.NumCPU(), 1); w > maxW {
		return maxW
	}
	return w
}

func buildSpatialSegments(offset int, duration float32, workers int) []spatialSegment {
	if workers <= 1 || duration <= 0 {
		return nil
	}
	start := float64(max(offset, 0))
	remaining := float64(duration) - start
	if remaining < 30 {
		return nil
	}
	effectiveWorkers := min(workers, int(remaining/20))
	if effectiveWorkers < 2 {
		return nil
	}
	const maxChunkSec = 120.0
	if remaining/float64(effectiveWorkers) <= maxChunkSec {
		if effectiveWorkers == 2 {
			seg0Dur := remaining * 0.55
			return []spatialSegment{
				{startSec: start, durSec: seg0Dur, isLast: false},
				{startSec: start + seg0Dur, durSec: 0, isLast: true},
			}
		}
		segDur := remaining / float64(effectiveWorkers)
		segs := make([]spatialSegment, effectiveWorkers)
		for i := range effectiveWorkers {
			isLast := i == effectiveWorkers-1
			dur := segDur
			if isLast {
				dur = 0
			}
			segs[i] = spatialSegment{
				startSec: start + float64(i)*segDur,
				durSec:   dur,
				isLast:   isLast,
			}
		}
		return segs
	}
	var segs []spatialSegment
	pos := start
	end := start + remaining
	for pos < end {
		rem := end - pos
		if rem <= maxChunkSec+30 {
			segs = append(segs, spatialSegment{startSec: pos, durSec: 0, isLast: true})
			break
		}
		segs = append(segs, spatialSegment{startSec: pos, durSec: maxChunkSec, isLast: false})
		pos += maxChunkSec
	}
	return segs
}

func buildSpatialMPVArgs(opts TranscodeOptions, mPath, pcmOutPath string) []string {
	return buildSpatialMPVSegmentArgs(opts, mPath, pcmOutPath, float64(max(opts.Offset, 0)), 0, false)
}

func buildSpatialMPVSegmentArgs(opts TranscodeOptions, mPath, pcmOutPath string, startSec, lengthSec float64, hrSeek bool) []string {
	cfg := conf.Server().Transcoding
	output := strings.ToLower(strings.TrimSpace(cfg.SpatialOutput))
	if output == "" {
		output = "binaural"
	}
	engine := strings.ToLower(strings.TrimSpace(cfg.SpatialEngine))
	if engine == "" {
		engine = "auto"
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.SpatialMode))
	if mode == "" {
		mode = "mid"
	}
	hrtfPath := resolveSpatialHRTFPath(mPath, cfg.SpatialHRTF)
	if hrtfPath != "" && fileExists(hrtfPath) != nil {
		log.Warn("Spatial HRTF file not found, falling back to built-in HRTF", "path", hrtfPath)
		hrtfPath = ""
	}

	args := []string{
		"--no-config",
		"--no-video",
		"--audio-display=no",
		"--no-terminal",
		"--msg-level=all=error",
		"--gapless-audio=no",
		"--audio-channels=stereo",
		"--audio-samplerate=48000",
		"--audio-format=float",
		"--ao=pcm",
		"--ao-pcm-waveheader=no",
		"--ao-pcm-file=" + pcmOutPath,
	}

	if startSec > 0 {
		if hrSeek {
			args = append(args, "--hr-seek=yes", "--start="+strconv.FormatFloat(startSec, 'f', 3, 64))
		} else {
			args = append(args, "--hr-seek=no", "--start="+strconv.FormatFloat(startSec, 'f', 3, 64))
		}
	}
	if lengthSec > 0 {
		args = append(args, "--length="+strconv.FormatFloat(lengthSec, 'f', 3, 64))
	}

	if isAC4Codec(opts.SourceCodec) {
		args = append(args,
			"--ad-ac4-output="+output,
			"--ad-ac4-engine="+engine,
			"--ad-ac4-mode="+mode,
			"--ad-ac4-head-track=off",
			"--ad-ac4-ctrl-port=0",
			"--ad-ac4-scene-port=0",
		)
		if output == "binaural" {
			args = append(args, "--ad-ac4-binaural=yes")
		} else {
			args = append(args, "--ad-ac4-binaural=no", "--ad-ac4-layout=stereo")
		}
		if hrtfPath != "" {
			args = append(args, "--ad-ac4-hrtf="+hrtfPath)
		}
		if cfg.SpatialDialogueEnhancement > 0 {
			args = append(args, "--ad-ac4-dialogue-enhancement="+strconv.Itoa(cfg.SpatialDialogueEnhancement))
		}
	} else {
		args = append(args,
			"--ad=joc,",
			"--ad-joc-output="+output,
			"--ad-joc-engine="+engine,
			"--ad-joc-mode="+mode,
			"--ad-joc-head-track=off",
			"--ad-joc-ctrl-port=0",
			"--ad-joc-scene-port=0",
		)
		if output == "binaural" {
			args = append(args, "--ad-joc-binaural=yes")
		} else {
			args = append(args, "--ad-joc-binaural=no", "--ad-joc-layout=stereo")
		}
		if hrtfPath != "" {
			args = append(args, "--ad-joc-hrtf="+hrtfPath)
		}
	}

	args = appendCustomSpatialMPVArgs(args, opts.SourceCodec, cfg.SpatialMPVArgs)
	args = append(args, "--", opts.FilePath)
	return args
}

func ParseSpatialMPVArgs(raw string) []string {
	var res []string
	for part := range strings.SplitSeq(raw, ",") {
		arg := strings.TrimSpace(part)
		if arg == "" || arg == "--" {
			continue
		}
		res = append(res, arg)
	}
	return res
}

func appendCustomSpatialMPVArgs(args []string, sourceCodec string, raw string) []string {
	ac4 := isAC4Codec(sourceCodec)
	for _, arg := range ParseSpatialMPVArgs(raw) {
		lower := strings.ToLower(arg)
		if ac4 && strings.HasPrefix(lower, "--ad-joc-") {
			continue
		}
		if !ac4 && strings.HasPrefix(lower, "--ad-ac4-") {
			continue
		}
		args = append(args, arg)
	}
	return args
}

func selectSpatialAACEncoder(ctx context.Context, cmdPath string) string {
	aacEncOnce.Do(func() {
		aacEncName = "aac"
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(probeCtx, cmdPath, "-hide_banner", "-encoders").Output() // #nosec
		if err == nil {
			switch {
			case parseEncodersOutput(out, "aac_at"):
				aacEncName = "aac_at"
			case parseEncodersOutput(out, "libfdk_aac"):
				aacEncName = "libfdk_aac"
			}
		}
		log.Info("Selected AAC encoder for spatial transcoding", "encoder", aacEncName)
	})
	return aacEncName
}

func buildSpatialFFmpegArgs(opts TranscodeOptions, inputPath string, encoder string) []string {
	bitRate := opts.BitRate
	if bitRate <= 0 {
		bitRate = 256
	}
	args := []string{
		"-v", "error",
		"-fflags", "+nobuffer",
		"-probesize", "32768",
		"-analyzeduration", "0",
		"-f", "f32le",
		"-ar", "48000",
		"-ac", "2",
		"-i", inputPath,
	}
	switch encoder {
	case "aac_at":
		args = append(args, "-c:a", "aac_at", "-aac_at_mode", "cbr", "-b:a", strconv.Itoa(bitRate)+"k")
	case "libfdk_aac":
		args = append(args, "-c:a", "libfdk_aac", "-b:a", strconv.Itoa(bitRate)+"k")
	default:
		args = append(args, "-c:a", "aac", "-b:a", strconv.Itoa(bitRate)+"k")
	}
	if opts.SampleRate > 0 && opts.SampleRate != 48000 {
		args = append(args, "-ar", strconv.Itoa(opts.SampleRate))
	}
	if opts.Channels > 0 && opts.Channels <= 2 {
		args = append(args, "-ac", strconv.Itoa(opts.Channels))
	}
	args = append(args,
		"-movflags", "empty_moov+default_base_moof+skip_trailer",
		"-frag_duration", "1024000",
		"-flush_packets", "1",
		"-f", "mp4",
		"-",
	)
	return args
}

type spatialPipeCmd struct {
	r      io.Reader
	pr     *io.PipeReader
	cancel context.CancelFunc
	closed *atomic.Bool
}

func (c *spatialPipeCmd) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *spatialPipeCmd) Close() error {
	c.closed.Store(true)
	c.cancel()
	return c.pr.Close()
}

const (
	fmp4SIDXTimescale    = 48000
	fmp4SIDXFragSamples  = 49152
	fmp4HeaderPrefixSize = 2048
)

var m4aFtypBox = []byte{
	0x00, 0x00, 0x00, 0x24,
	'f', 't', 'y', 'p',
	'M', '4', 'A', ' ',
	0x00, 0x00, 0x00, 0x01,
	'M', '4', 'A', ' ',
	'm', 'p', '4', '2',
	'i', 's', 'o', 'm',
	'i', 's', 'o', '5',
	'i', 's', 'o', '6',
}

func spatialFMP4Stride(bitRate int) int64 {
	if bitRate <= 0 {
		bitRate = 256
	}
	s := int64(math.Ceil(float64(bitRate)*128.0*1.20)) + 1024
	if s < 8192 {
		s = 8192
	}
	return (s + 15) &^ 15
}

func buildFixedStrideSIDX(durationSec float32, stride int64) ([]byte, int) {
	if durationSec <= 0 || stride <= 0 {
		return nil, 0
	}
	totalSamples := int64(math.Round(float64(durationSec) * fmp4SIDXTimescale))
	if totalSamples <= 0 {
		return nil, 0
	}
	segCount := int((totalSamples + fmp4SIDXFragSamples - 1) / fmp4SIDXFragSamples)
	if segCount < 1 {
		segCount = 1
	}
	if segCount > math.MaxUint16 {
		segCount = math.MaxUint16
	}
	boxSize := 40 + 12*segCount
	sidx := make([]byte, boxSize)
	binary.BigEndian.PutUint32(sidx[0:4], uint32(boxSize))
	copy(sidx[4:8], "sidx")
	binary.BigEndian.PutUint32(sidx[8:12], 0x01000000)
	binary.BigEndian.PutUint32(sidx[12:16], 1)
	binary.BigEndian.PutUint32(sidx[16:20], fmp4SIDXTimescale)
	binary.BigEndian.PutUint16(sidx[38:40], uint16(segCount))
	refSize := uint32(stride) & 0x7fffffff
	rem := totalSamples
	for i := range segCount {
		dur := int64(fmp4SIDXFragSamples)
		if i == segCount-1 && rem > 0 && rem < dur {
			dur = rem
		}
		rem -= dur
		off := 40 + i*12
		binary.BigEndian.PutUint32(sidx[off:off+4], refSize)
		binary.BigEndian.PutUint32(sidx[off+4:off+8], uint32(dur))
		binary.BigEndian.PutUint32(sidx[off+8:off+12], 0x90000000)
	}
	return sidx, segCount
}

type fmp4DurationPatcher struct {
	src              io.Reader
	duration         float32
	stride           int64
	skipHeader       bool
	seqOffset        uint32
	decodeTimeOffset uint64
	headerDone       bool
	eof              bool
	buf              []byte
	pos              int
}

func newFMP4DurationPatcher(src io.Reader, duration float32, bitRate int) *fmp4DurationPatcher {
	return &fmp4DurationPatcher{
		src:      src,
		duration: duration,
		stride:   spatialFMP4Stride(bitRate),
	}
}

func newFMP4SeekPatcher(src io.Reader, bitRate int, seqOffset uint32, decodeTimeOffset uint64) *fmp4DurationPatcher {
	return &fmp4DurationPatcher{
		src:              src,
		stride:           spatialFMP4Stride(bitRate),
		skipHeader:       true,
		seqOffset:        seqOffset,
		decodeTimeOffset: decodeTimeOffset,
	}
}

func patchFMP4Moof(moof []byte, seqOffset uint32, decodeTimeOffset uint64) {
	for pos := 8; pos+8 <= len(moof); {
		sz := int(binary.BigEndian.Uint32(moof[pos : pos+4]))
		if sz < 8 || pos+sz > len(moof) {
			break
		}
		switch string(moof[pos+4 : pos+8]) {
		case "mfhd":
			if seqOffset > 0 && sz >= 16 {
				seq := binary.BigEndian.Uint32(moof[pos+12 : pos+16])
				binary.BigEndian.PutUint32(moof[pos+12:pos+16], seq+seqOffset)
			}
		case "traf":
			if decodeTimeOffset > 0 {
				for tpos := pos + 8; tpos+8 <= pos+sz; {
					tsz := int(binary.BigEndian.Uint32(moof[tpos : tpos+4]))
					if tsz < 8 || tpos+tsz > pos+sz {
						break
					}
					if string(moof[tpos+4:tpos+8]) == "tfdt" {
						ver := moof[tpos+8]
						if ver == 0 && tsz >= 16 {
							cur := uint64(binary.BigEndian.Uint32(moof[tpos+12 : tpos+16]))
							binary.BigEndian.PutUint32(moof[tpos+12:tpos+16], uint32(cur+decodeTimeOffset))
						} else if ver == 1 && tsz >= 20 {
							cur := binary.BigEndian.Uint64(moof[tpos+12 : tpos+20])
							binary.BigEndian.PutUint64(moof[tpos+12:tpos+20], cur+decodeTimeOffset)
						}
						break
					}
					tpos += tsz
				}
			}
		}
		pos += sz
	}
}

func (p *fmp4DurationPatcher) Read(b []byte) (int, error) {
	for {
		if p.pos < len(p.buf) {
			n := copy(b, p.buf[p.pos:])
			p.pos += n
			if p.pos >= len(p.buf) {
				p.buf = nil
				p.pos = 0
			}
			return n, nil
		}
		if p.eof {
			return 0, io.EOF
		}
		if !p.headerDone {
			p.headerDone = true
			if err := p.loadAndPatch(); err != nil && len(p.buf) == 0 {
				return 0, err
			}
			continue
		}
		if err := p.loadNextFragment(); err != nil {
			if len(p.buf) > 0 {
				if err == io.EOF {
					p.eof = true
				}
				continue
			}
			return 0, err
		}
	}
}

func readMP4Box(src io.Reader) (string, []byte, error) {
	var hdr [8]byte
	n, err := io.ReadFull(src, hdr[:])
	if err != nil {
		if n > 0 {
			return "", hdr[:n], err
		}
		return "", nil, err
	}
	boxSize := int(binary.BigEndian.Uint32(hdr[0:4]))
	boxType := string(hdr[4:8])
	if boxSize < 8 || boxSize > 16*1024*1024 {
		return boxType, hdr[:], nil
	}
	box := make([]byte, boxSize)
	copy(box, hdr[:])
	rn, rErr := io.ReadFull(src, box[8:])
	if rErr != nil {
		return boxType, box[:8+rn], rErr
	}
	return boxType, box, nil
}

func (p *fmp4DurationPatcher) loadAndPatch() error {
	const maxHeaderBytes = 64 * 1024
	if p.skipHeader {
		skipped := 0
		for skipped < maxHeaderBytes {
			boxType, box, err := readMP4Box(p.src)
			if len(box) > 0 {
				skipped += len(box)
				if boxType == "ftyp" && err == nil {
					continue
				}
				if boxType == "moov" && err == nil {
					return nil
				}
				if boxType == "moof" || boxType == "mdat" {
					if boxType == "moof" && (p.seqOffset > 0 || p.decodeTimeOffset > 0) {
						patchFMP4Moof(box, p.seqOffset, p.decodeTimeOffset)
					}
					p.buf = append(p.buf, box...)
					return err
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	for len(p.buf) < maxHeaderBytes {
		boxType, box, err := readMP4Box(p.src)
		if len(box) > 0 {
			if boxType == "ftyp" && err == nil {
				p.buf = append(p.buf, m4aFtypBox...)
				continue
			}
			if boxType == "moov" && err == nil {
				targetMoov := max(fmp4HeaderPrefixSize-len(p.buf), 0)
				p.buf = append(p.buf, patchFMP4Moov(box, p.duration, targetMoov)...)
				if sidx, _ := buildFixedStrideSIDX(p.duration, p.stride); len(sidx) > 0 {
					p.buf = append(p.buf, sidx...)
				}
				return nil
			}
			p.buf = append(p.buf, box...)
		}
		if err != nil {
			return err
		}
		if boxType == "moof" || boxType == "mdat" {
			return nil
		}
	}
	return nil
}

func (p *fmp4DurationPatcher) loadNextFragment() error {
	boxType, box, err := readMP4Box(p.src)
	if len(box) == 0 {
		return err
	}
	if boxType != "moof" || err != nil {
		p.buf = box
		p.pos = 0
		return err
	}
	if p.seqOffset > 0 || p.decodeTimeOffset > 0 {
		patchFMP4Moof(box, p.seqOffset, p.decodeTimeOffset)
	}
	nextType, nextBox, nextErr := readMP4Box(p.src)
	pairLen := int64(len(box) + len(nextBox))
	capLen := pairLen
	var pad int64
	if nextType == "mdat" && nextErr == nil && p.stride > 0 && pairLen <= p.stride-8 {
		pad = p.stride - pairLen
		capLen = p.stride
	}
	out := make([]byte, 0, capLen)
	out = append(out, box...)
	out = append(out, nextBox...)
	if pad >= 8 {
		freeBox := make([]byte, pad)
		binary.BigEndian.PutUint32(freeBox[0:4], uint32(pad))
		copy(freeBox[4:8], "free")
		out = append(out, freeBox...)
	}
	p.buf = out
	p.pos = 0
	return nextErr
}

func patchTrakDurations(trak []byte, mvhdDur uint64, durationSec float32) []byte {
	buf := slices.Clone(trak)
	for pos := 8; pos+8 <= len(buf); {
		sz := int(binary.BigEndian.Uint32(buf[pos : pos+4]))
		if sz < 8 || pos+sz > len(buf) {
			break
		}
		switch string(buf[pos+4 : pos+8]) {
		case "tkhd":
			ver := buf[pos+8]
			if ver == 0 && sz >= 32 && mvhdDur <= math.MaxUint32 {
				binary.BigEndian.PutUint32(buf[pos+28:pos+32], uint32(mvhdDur))
			} else if ver == 1 && sz >= 44 {
				binary.BigEndian.PutUint64(buf[pos+36:pos+44], mvhdDur)
			}
		case "mdia":
			for mpos := pos + 8; mpos+8 <= pos+sz; {
				msz := int(binary.BigEndian.Uint32(buf[mpos : mpos+4]))
				if msz < 8 || mpos+msz > pos+sz {
					break
				}
				if string(buf[mpos+4:mpos+8]) == "mdhd" {
					ver := buf[mpos+8]
					if ver == 0 && msz >= 28 {
						mdTS := binary.BigEndian.Uint32(buf[mpos+20 : mpos+24])
						if mdTS > 0 {
							mdDur := uint64(math.Round(float64(durationSec) * float64(mdTS)))
							if mdDur <= math.MaxUint32 {
								binary.BigEndian.PutUint32(buf[mpos+24:mpos+28], uint32(mdDur))
							}
						}
					} else if ver == 1 && msz >= 40 {
						mdTS := binary.BigEndian.Uint32(buf[mpos+28 : mpos+32])
						if mdTS > 0 {
							mdDur := uint64(math.Round(float64(durationSec) * float64(mdTS)))
							binary.BigEndian.PutUint64(buf[mpos+32:mpos+40], mdDur)
						}
					}
					break
				}
				mpos += msz
			}
		}
		pos += sz
	}
	return buf
}

func patchFMP4Moov(moov []byte, durationSec float32, targetSize int) []byte {
	if len(moov) < 16 || durationSec <= 0 {
		return moov
	}
	var timescale uint32
	for pos := 8; pos+8 <= len(moov); {
		sz := int(binary.BigEndian.Uint32(moov[pos : pos+4]))
		if sz < 8 || pos+sz > len(moov) {
			return moov
		}
		if string(moov[pos+4:pos+8]) == "mvhd" {
			if sz >= 28 && moov[pos+8] == 0 {
				timescale = binary.BigEndian.Uint32(moov[pos+20 : pos+24])
			} else if sz >= 40 && moov[pos+8] == 1 {
				timescale = binary.BigEndian.Uint32(moov[pos+28 : pos+32])
			}
			break
		}
		pos += sz
	}
	if timescale == 0 {
		return moov
	}
	dur := uint64(math.Round(float64(durationSec) * float64(timescale)))
	if dur == 0 {
		return moov
	}

	capSize := len(moov) + 20
	if targetSize > capSize {
		capSize = targetSize
	}
	out := make([]byte, 0, capSize)
	out = append(out, moov[:8]...)
	var newMvex []byte

	for pos := 8; pos+8 <= len(moov); {
		sz := int(binary.BigEndian.Uint32(moov[pos : pos+4]))
		if sz < 8 || pos+sz > len(moov) {
			return moov
		}
		typ := string(moov[pos+4 : pos+8])
		child := moov[pos : pos+sz]
		switch typ {
		case "mvhd":
			mb := slices.Clone(child)
			if mb[8] == 0 && sz >= 28 && dur <= math.MaxUint32 {
				binary.BigEndian.PutUint32(mb[24:28], uint32(dur))
			} else if mb[8] == 1 && sz >= 40 {
				binary.BigEndian.PutUint64(mb[32:40], dur)
			}
			out = append(out, mb...)
		case "trak":
			out = append(out, patchTrakDurations(child, dur, durationSec)...)
		case "mvex":
			mehd := make([]byte, 20)
			binary.BigEndian.PutUint32(mehd[0:4], 20)
			copy(mehd[4:8], "mehd")
			binary.BigEndian.PutUint32(mehd[8:12], 0x01000000)
			binary.BigEndian.PutUint64(mehd[12:20], dur)
			mv := make([]byte, 0, len(child)+20)
			mv = append(mv, child[:8]...)
			mv = append(mv, mehd...)
			for mpos := 8; mpos+8 <= len(child); {
				msz := int(binary.BigEndian.Uint32(child[mpos : mpos+4]))
				if msz < 8 || mpos+msz > len(child) {
					break
				}
				if string(child[mpos+4:mpos+8]) != "mehd" {
					mv = append(mv, child[mpos:mpos+msz]...)
				}
				mpos += msz
			}
			binary.BigEndian.PutUint32(mv[0:4], uint32(len(mv)))
			newMvex = mv
		case "udta":
		default:
			out = append(out, child...)
		}
		pos += sz
	}

	if newMvex == nil {
		return moov
	}
	if targetSize > 0 {
		if pad := targetSize - (len(out) + len(newMvex)); pad >= 8 {
			freeBox := make([]byte, pad)
			binary.BigEndian.PutUint32(freeBox[0:4], uint32(pad))
			copy(freeBox[4:8], "free")
			out = append(out, freeBox...)
		}
	}
	out = append(out, newMvex...)
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out
}

type skipBytesWriter struct {
	w         io.Writer
	remaining int64
}

func (s *skipBytesWriter) Write(p []byte) (int, error) {
	n := len(p)
	if s.remaining > 0 {
		if int64(n) <= s.remaining {
			s.remaining -= int64(n)
			return n, nil
		}
		p = p[s.remaining:]
		s.remaining = 0
	}
	if _, err := s.w.Write(p); err != nil {
		return 0, err
	}
	return n, nil
}

func (e *ffmpeg) transcodeSpatialWithMPV(ctx context.Context, opts TranscodeOptions) (io.ReadCloser, error) {
	ffPath, err := ffmpegCmd()
	if err != nil {
		return nil, err
	}
	mPath, err := mpvCmd()
	if err != nil {
		return nil, err
	}
	encoder := selectSpatialAACEncoder(ctx, ffPath)

	if runtime.GOOS == "windows" {
		return e.transcodeSpatialWithMPVTempPCM(ctx, mPath, ffPath, encoder, opts)
	}

	if !opts.SpatialSkipHead {
		workers := resolveSpatialWorkers()
		if segments := buildSpatialSegments(opts.Offset, opts.Duration, workers); len(segments) > 1 {
			return e.transcodeSpatialParallelWithMPV(ctx, mPath, ffPath, encoder, opts, workers, segments)
		}
	}

	pcmR, pcmW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating pcm pipe: %w", err)
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	var mpvArgs []string
	var skipPCMBytes int64
	mpvStart := float64(max(opts.Offset, 0))
	if opts.SpatialSkipHead {
		const preRollSec = 0.256
		mpvStart = opts.SpatialStartSec
		if mpvStart > preRollSec {
			mpvStart -= preRollSec
			skipPCMBytes = int64(math.Round(preRollSec*spatialPCMSampleRate)) * spatialPCMBytesPerFrame
		}
		mpvArgs = buildSpatialMPVSegmentArgs(opts, mPath, "/dev/fd/3", mpvStart, 0, true)
	} else {
		mpvArgs = buildSpatialMPVArgs(opts, mPath, "/dev/fd/3")
	}
	ffArgs := buildSpatialFFmpegArgs(opts, "pipe:0", encoder)

	log.Debug(ctx, "Executing spatial mpv+ffmpeg pipeline", "codec", opts.SourceCodec, "offset", opts.Offset, "startSec", mpvStart, "seekMode", opts.SpatialSkipHead, "encoder", encoder, "mpv", append([]string{mPath}, mpvArgs...), "ffmpeg", append([]string{ffPath}, ffArgs...))

	pr, pw := io.Pipe()

	fCmd := exec.CommandContext(pipeCtx, ffPath, ffArgs...)
	fCmd.Stdin = pcmR
	fCmd.Stdout = pw
	ffStderr := &bytes.Buffer{}
	ffStderrWriter := &limitedWriter{buf: ffStderr, limit: 4096}
	if log.IsGreaterOrEqualTo(log.LevelTrace) {
		fCmd.Stderr = io.MultiWriter(os.Stderr, ffStderrWriter)
	} else {
		fCmd.Stderr = ffStderrWriter
	}

	if err := fCmd.Start(); err != nil {
		cancel()
		_ = pcmR.Close()
		_ = pcmW.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, fmt.Errorf("starting ffmpeg: %w", err)
	}
	_ = pcmR.Close()

	var expectedBytes int64
	if rem := float64(opts.Duration) - mpvStart; rem > 0 {
		expectedBytes = int64(math.Round(rem*spatialPCMSampleRate)) * spatialPCMBytesPerFrame
	}

	closed := &atomic.Bool{}
	go func() {
		ffDone := make(chan error, 1)
		go func() {
			ffDone <- fCmd.Wait()
		}()

		var pcmDst io.Writer = pcmW
		if skipPCMBytes > 0 {
			pcmDst = &skipBytesWriter{w: pcmW, remaining: skipPCMBytes}
		}
		_, _, mpvErr := runSpatialMPVSegment(pipeCtx, mPath, mpvArgs, pcmDst, 0, 0, expectedBytes)
		_ = pcmW.Close()
		if mpvErr != nil {
			cancel()
		}
		ffErr := <-ffDone
		cancel()

		if closed.Load() {
			_ = pw.Close()
			return
		}
		if ffErr != nil {
			errMsg := fmt.Sprintf("ffmpeg spatial encode failed: %v", ffErr)
			if s := strings.TrimSpace(ffStderr.String()); s != "" {
				errMsg += ": " + s
			}
			if mpvErr != nil {
				errMsg += " (mpv: " + mpvErr.Error() + ")"
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}
		if mpvErr != nil {
			_ = pw.CloseWithError(mpvErr)
			return
		}
		_ = pw.Close()
	}()

	var reader io.Reader = pr
	if opts.SpatialSkipHead {
		reader = newFMP4SeekPatcher(pr, opts.BitRate, opts.SpatialSeqOffset, uint64(opts.SpatialSeqOffset)*fmp4SIDXFragSamples)
	} else if remaining := opts.Duration - float32(opts.Offset); remaining > 0 {
		reader = newFMP4DurationPatcher(pr, remaining, opts.BitRate)
	}
	return &spatialPipeCmd{
		r:      reader,
		pr:     pr,
		cancel: cancel,
		closed: closed,
	}, nil
}

type spatialSegResult struct {
	data       []byte
	tail       []byte
	reachedEOF bool
	err        error
}

func crossfadeF32LE(prevTail, nextHead []byte) {
	n := min(len(prevTail), len(nextHead))
	frames := n / spatialPCMBytesPerFrame
	if frames <= 0 {
		return
	}
	denom := float32(frames)
	for f := range frames {
		alpha := float32(f) / denom
		inv := 1 - alpha
		base := f * spatialPCMBytesPerFrame
		for ch := range 2 {
			off := base + ch*4
			a := math.Float32frombits(binary.LittleEndian.Uint32(prevTail[off : off+4]))
			b := math.Float32frombits(binary.LittleEndian.Uint32(nextHead[off : off+4]))
			v := a*inv + b*alpha
			binary.LittleEndian.PutUint32(nextHead[off:off+4], math.Float32bits(v))
		}
	}
}

func runSpatialMPVSegment(ctx context.Context, mPath string, args []string, dst io.Writer, targetBytes, fadeBytes, expectedBytes int64) ([]byte, bool, error) {
	segR, segW, err := os.Pipe()
	if err != nil {
		return nil, false, fmt.Errorf("creating segment pcm pipe: %w", err)
	}
	segCtx, segCancel := context.WithCancel(ctx)
	defer segCancel()

	mCmd := exec.CommandContext(segCtx, mPath, args...)
	mCmd.ExtraFiles = []*os.File{segW}
	mCmd.Stdout = io.Discard
	mpvStderr := &bytes.Buffer{}
	mpvStderrWriter := &limitedWriter{buf: mpvStderr, limit: 4096}
	if log.IsGreaterOrEqualTo(log.LevelTrace) {
		mCmd.Stderr = io.MultiWriter(os.Stderr, mpvStderrWriter)
	} else {
		mCmd.Stderr = mpvStderrWriter
	}

	if err := mCmd.Start(); err != nil {
		_ = segR.Close()
		_ = segW.Close()
		return nil, false, fmt.Errorf("starting mpv segment: %w", err)
	}
	_ = segW.Close()

	type pcmReadItem struct {
		data []byte
		err  error
	}
	readCh := make(chan pcmReadItem, 4)
	stopRead := make(chan struct{})
	go func() {
		defer close(readCh)
		for {
			buf := make([]byte, 32*1024)
			n, rErr := segR.Read(buf)
			if n > 0 {
				select {
				case readCh <- pcmReadItem{data: buf[:n]}:
				case <-stopRead:
					return
				}
			}
			if rErr != nil {
				select {
				case readCh <- pcmReadItem{err: rErr}:
				case <-stopRead:
				}
				return
			}
		}
	}()

	var tail []byte
	if targetBytes > 0 && fadeBytes > 0 {
		tail = make([]byte, 0, fadeBytes)
	}
	var written int64
	var readErr error
	var writeErr error
	trimmed := false
	eofStalled := false
	gotAny := false
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()

readLoop:
	for {
		var idleLimit time.Duration
		switch {
		case !gotAny:
			idleLimit = 20 * time.Second
		case targetBytes == 0 && expectedBytes > 0 && written >= int64(float64(expectedBytes)*0.94):
			idleLimit = 1500 * time.Millisecond
		case targetBytes == 0 && expectedBytes <= 0:
			idleLimit = 5 * time.Second
		default:
			idleLimit = 10 * time.Second
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(idleLimit)

		var item pcmReadItem
		var ok bool
		select {
		case item, ok = <-readCh:
			if !ok {
				break readLoop
			}
		case <-timer.C:
			if gotAny && targetBytes == 0 && (expectedBytes <= 0 || written >= int64(float64(expectedBytes)*0.94)) {
				eofStalled = true
			} else {
				readErr = fmt.Errorf("mpv pcm stall after %s (written=%d, expected=%d)", idleLimit, written, expectedBytes)
			}
			break readLoop
		case <-segCtx.Done():
			readErr = segCtx.Err()
			break readLoop
		}

		if len(item.data) > 0 {
			gotAny = true
			chunk := item.data
			if targetBytes > 0 {
				if written < targetBytes {
					needMain := targetBytes - written
					take := min(int64(len(chunk)), needMain)
					if _, wErr := dst.Write(chunk[:take]); wErr != nil {
						writeErr = wErr
						break readLoop
					}
					written += take
					chunk = chunk[take:]
				}
				if len(chunk) > 0 && int64(len(tail)) < fadeBytes {
					needFade := fadeBytes - int64(len(tail))
					take := min(int64(len(chunk)), needFade)
					tail = append(tail, chunk[:take]...)
				}
				if written >= targetBytes && int64(len(tail)) >= fadeBytes {
					trimmed = true
					break readLoop
				}
			} else {
				if _, wErr := dst.Write(chunk); wErr != nil {
					writeErr = wErr
					break readLoop
				}
				written += int64(len(chunk))
			}
		}
		if item.err != nil {
			if item.err != io.EOF {
				readErr = item.err
			}
			break readLoop
		}
	}

	close(stopRead)
	if trimmed || eofStalled || writeErr != nil || readErr != nil {
		segCancel()
	}
	_ = segR.Close()
	waitErr := mCmd.Wait()

	if eofStalled {
		log.Debug(ctx, "mpv EOF exit stalled, forcing release", "written", written, "expected", expectedBytes)
	}
	if writeErr != nil {
		return nil, false, writeErr
	}
	if readErr != nil {
		return nil, false, readErr
	}
	if !trimmed && !eofStalled && waitErr != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		errMsg := fmt.Sprintf("mpv spatial decode failed: %v", waitErr)
		if s := strings.TrimSpace(mpvStderr.String()); s != "" {
			errMsg += ": " + s
		}
		return nil, false, errors.New(errMsg)
	}
	reachedEOF := targetBytes > 0 && written < targetBytes
	return tail, reachedEOF, nil
}

func (e *ffmpeg) transcodeSpatialParallelWithMPV(ctx context.Context, mPath, ffPath, encoder string, opts TranscodeOptions, workers int, segments []spatialSegment) (io.ReadCloser, error) {
	pcmR, pcmW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating pcm pipe: %w", err)
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	segCtx, segCancel := context.WithCancel(pipeCtx)
	ffArgs := buildSpatialFFmpegArgs(opts, "pipe:0", encoder)
	seg0Args := buildSpatialMPVSegmentArgs(opts, mPath, "/dev/fd/3", segments[0].startSec, segments[0].durSec+0.5, false)

	log.Debug(ctx, "Executing parallel spatial mpv+ffmpeg pipeline", "codec", opts.SourceCodec, "offset", opts.Offset, "encoder", encoder, "workers", workers, "segments", len(segments), "mpv0", append([]string{mPath}, seg0Args...), "ffmpeg", append([]string{ffPath}, ffArgs...))

	pr, pw := io.Pipe()

	fCmd := exec.CommandContext(pipeCtx, ffPath, ffArgs...)
	fCmd.Stdin = pcmR
	fCmd.Stdout = pw
	ffStderr := &bytes.Buffer{}
	ffStderrWriter := &limitedWriter{buf: ffStderr, limit: 4096}
	if log.IsGreaterOrEqualTo(log.LevelTrace) {
		fCmd.Stderr = io.MultiWriter(os.Stderr, ffStderrWriter)
	} else {
		fCmd.Stderr = ffStderrWriter
	}

	if err := fCmd.Start(); err != nil {
		segCancel()
		cancel()
		_ = pcmR.Close()
		_ = pcmW.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, fmt.Errorf("starting ffmpeg: %w", err)
	}
	_ = pcmR.Close()

	closed := &atomic.Bool{}
	go func() {
		ffDone := make(chan error, 1)
		go func() {
			ffDone <- fCmd.Wait()
		}()

		sem := make(chan struct{}, workers)
		bufLimit := make(chan struct{}, workers)
		results := make([]chan spatialSegResult, len(segments))
		for i := 1; i < len(segments); i++ {
			results[i] = make(chan spatialSegResult, 1)
		}

		sem <- struct{}{}
		go func() {
			for i := 1; i < len(segments); i++ {
				select {
				case bufLimit <- struct{}{}:
				case <-segCtx.Done():
					return
				}
				select {
				case sem <- struct{}{}:
				case <-segCtx.Done():
					return
				}
				idx := i
				seg := segments[idx]
				go func() {
					defer func() { <-sem }()
					var targetBytes, fadeBytes, expectedBytes int64
					var lengthSec float64
					if !seg.isLast {
						targetBytes = int64(math.Round(seg.durSec*spatialPCMSampleRate)) * spatialPCMBytesPerFrame
						fadeBytes = spatialCrossfadeFrames * spatialPCMBytesPerFrame
						lengthSec = seg.durSec + 0.5
					} else if rem := float64(opts.Duration) - seg.startSec; rem > 0 {
						expectedBytes = int64(math.Round(rem*spatialPCMSampleRate)) * spatialPCMBytesPerFrame
					}
					args := buildSpatialMPVSegmentArgs(opts, mPath, "/dev/fd/3", seg.startSec, lengthSec, true)
					var buf bytes.Buffer
					if targetBytes > 0 {
						buf.Grow(int(targetBytes))
					}
					tail, reachedEOF, segErr := runSpatialMPVSegment(segCtx, mPath, args, &buf, targetBytes, fadeBytes, expectedBytes)
					if segErr != nil && segCtx.Err() == nil {
						buf.Reset()
						fallbackArgs := buildSpatialMPVSegmentArgs(opts, mPath, "/dev/fd/3", seg.startSec, lengthSec, false)
						tail, reachedEOF, segErr = runSpatialMPVSegment(segCtx, mPath, fallbackArgs, &buf, targetBytes, fadeBytes, expectedBytes)
					}
					results[idx] <- spatialSegResult{
						data:       buf.Bytes(),
						tail:       tail,
						reachedEOF: reachedEOF,
						err:        segErr,
					}
				}()
			}
		}()

		target0 := int64(math.Round(segments[0].durSec*spatialPCMSampleRate)) * spatialPCMBytesPerFrame
		fade0 := int64(spatialCrossfadeFrames * spatialPCMBytesPerFrame)
		prevTail, reachedEOF, mpvErr := runSpatialMPVSegment(segCtx, mPath, seg0Args, pcmW, target0, fade0, 0)
		<-sem

		if mpvErr == nil && !reachedEOF {
			for i := 1; i < len(segments); i++ {
				var res spatialSegResult
				select {
				case res = <-results[i]:
				case <-segCtx.Done():
					mpvErr = segCtx.Err()
				}
				if mpvErr != nil {
					break
				}
				<-bufLimit
				if res.err != nil {
					mpvErr = res.err
					break
				}
				if len(prevTail) > 0 && len(res.data) > 0 {
					crossfadeF32LE(prevTail, res.data)
				} else if len(prevTail) > 0 {
					if _, wErr := pcmW.Write(prevTail); wErr != nil {
						mpvErr = wErr
						break
					}
				}
				if len(res.data) > 0 {
					if _, wErr := pcmW.Write(res.data); wErr != nil {
						mpvErr = wErr
						break
					}
				}
				prevTail = res.tail
				if res.reachedEOF {
					if len(prevTail) > 0 {
						_, _ = pcmW.Write(prevTail)
					}
					break
				}
			}
		} else if mpvErr == nil && len(prevTail) > 0 {
			_, _ = pcmW.Write(prevTail)
		}

		segCancel()
		_ = pcmW.Close()
		if mpvErr != nil {
			cancel()
		}
		ffErr := <-ffDone
		cancel()

		if closed.Load() {
			_ = pw.Close()
			return
		}
		if ffErr != nil {
			errMsg := fmt.Sprintf("ffmpeg spatial encode failed: %v", ffErr)
			if s := strings.TrimSpace(ffStderr.String()); s != "" {
				errMsg += ": " + s
			}
			if mpvErr != nil {
				errMsg += " (mpv: " + mpvErr.Error() + ")"
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}
		if mpvErr != nil {
			_ = pw.CloseWithError(mpvErr)
			return
		}
		_ = pw.Close()
	}()

	var reader io.Reader = pr
	if remaining := opts.Duration - float32(opts.Offset); remaining > 0 {
		reader = newFMP4DurationPatcher(pr, remaining, opts.BitRate)
	}
	return &spatialPipeCmd{
		r:      reader,
		pr:     pr,
		cancel: cancel,
		closed: closed,
	}, nil
}

func (e *ffmpeg) transcodeSpatialWithMPVTempPCM(ctx context.Context, mPath, ffPath, encoder string, opts TranscodeOptions) (io.ReadCloser, error) {
	tmpFile, err := os.CreateTemp("", "nd-spatial-*.pcm")
	if err != nil {
		return nil, fmt.Errorf("creating temp pcm file: %w", err)
	}
	tmpPcmPath := tmpFile.Name()
	_ = tmpFile.Close()

	pipeCtx, cancel := context.WithCancel(ctx)
	mpvArgs := buildSpatialMPVArgs(opts, mPath, tmpPcmPath)
	ffArgs := buildSpatialFFmpegArgs(opts, tmpPcmPath, encoder)

	log.Debug(ctx, "Executing spatial mpv+ffmpeg temp-pcm pipeline", "codec", opts.SourceCodec, "offset", opts.Offset, "encoder", encoder, "mpv", append([]string{mPath}, mpvArgs...), "ffmpeg", append([]string{ffPath}, ffArgs...))

	pr, pw := io.Pipe()
	closed := &atomic.Bool{}

	go func() {
		defer cancel()
		defer func() { _ = os.Remove(tmpPcmPath) }()

		mCmd := exec.CommandContext(pipeCtx, mPath, mpvArgs...) // #nosec
		mCmd.Stdout = io.Discard
		mpvStderr := &bytes.Buffer{}
		mpvStderrWriter := &limitedWriter{buf: mpvStderr, limit: 4096}
		if log.IsGreaterOrEqualTo(log.LevelTrace) {
			mCmd.Stderr = io.MultiWriter(os.Stderr, mpvStderrWriter)
		} else {
			mCmd.Stderr = mpvStderrWriter
		}

		if err := mCmd.Run(); err != nil {
			if closed.Load() {
				_ = pw.Close()
				return
			}
			errMsg := fmt.Sprintf("mpv spatial decode failed: %v", err)
			if s := strings.TrimSpace(mpvStderr.String()); s != "" {
				errMsg += ": " + s
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}

		fCmd := exec.CommandContext(pipeCtx, ffPath, ffArgs...) // #nosec
		fCmd.Stdout = pw
		ffStderr := &bytes.Buffer{}
		ffStderrWriter := &limitedWriter{buf: ffStderr, limit: 4096}
		if log.IsGreaterOrEqualTo(log.LevelTrace) {
			fCmd.Stderr = io.MultiWriter(os.Stderr, ffStderrWriter)
		} else {
			fCmd.Stderr = ffStderrWriter
		}

		if err := fCmd.Run(); err != nil {
			if closed.Load() {
				_ = pw.Close()
				return
			}
			errMsg := fmt.Sprintf("ffmpeg spatial encode failed: %v", err)
			if s := strings.TrimSpace(ffStderr.String()); s != "" {
				errMsg += ": " + s
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}

		_ = pw.Close()
	}()

	var reader io.Reader = pr
	if remaining := opts.Duration - float32(opts.Offset); remaining > 0 {
		reader = newFMP4DurationPatcher(pr, remaining, opts.BitRate)
	}
	return &spatialPipeCmd{
		r:      reader,
		pr:     pr,
		cancel: cancel,
		closed: closed,
	}, nil
}

// These variables are accessible here for tests. Do not use them directly in production code. Use ffmpegCmd() instead.
var (
	ffOnce     sync.Once
	ffmpegPath string
	ffmpegErr  error
	mpvOnce    sync.Once
	mpvPath    string
	mpvErr     error
	probeOnce  sync.Once
	probeAvail bool
	aacEncOnce sync.Once
	aacEncName string
	animWebP   encoderProbe
)
