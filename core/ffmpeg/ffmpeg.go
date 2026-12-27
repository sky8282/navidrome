package ffmpeg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	Command     string // DB command template (used to detect custom vs default)
	Format      string // Target format (mp3, opus, aac, flac)
	FilePath    string
	SourceCodec string
	BitRate     int     // kbps, 0 = codec default
	SampleRate  int     // 0 = no constraint
	Channels    int     // 0 = no constraint
	BitDepth    int     // 0 = no constraint; valid values: 16, 24, 32
	Offset      int     // seconds
	Duration    float32 // seconds; 0 = unknown. Only used to repair a header ffmpeg piped out unfinished.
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
			if s.Disposition.AttachedPic == 1 {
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

func shouldUseSpatialMPV(opts TranscodeOptions) bool {
	if !conf.Server().Transcoding.SpatialEnabled || !strings.EqualFold(opts.Format, "aac") || !isSpatialCodec(opts.SourceCodec) {
		return false
	}
	_, err := mpvCmd()
	return err == nil
}

func mpvCmd() (string, error) {
	mpvOnce.Do(func() {
		if conf.Server().MPVPath != "" {
			mpvPath, mpvErr = exec.LookPath(conf.Server().MPVPath)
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

func buildSpatialMPVArgs(opts TranscodeOptions, mPath, pcmOutPath string) []string {
	cfg := conf.Server().Transcoding
	output := cfg.SpatialOutput
	if output == "" {
		output = "binaural"
	}
	engine := cfg.SpatialEngine
	if engine == "" {
		engine = "auto"
	}
	mode := cfg.SpatialMode
	if mode == "" {
		mode = "mid"
	}
	hrtfPath := resolveSpatialHRTFPath(mPath, cfg.SpatialHRTF)

	args := []string{
		"--no-config",
		"--no-video",
		"--audio-display=no",
		"--no-terminal",
		"--really-quiet",
		"--gapless-audio=no",
		"--audio-channels=stereo",
		"--audio-samplerate=48000",
		"--audio-format=float",
		"--ao=pcm",
		"--ao-pcm-waveheader=no",
		"--ao-pcm-file=" + pcmOutPath,
	}

	if opts.Offset > 0 {
		args = append(args, "--start="+strconv.Itoa(opts.Offset))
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
			"--ad-joc-output="+output,
			"--ad-joc-engine="+engine,
			"--ad-joc-mode="+mode,
			"--ad-joc-head-track=off",
			"--ad-joc-ctrl-port=0",
			"--ad-joc-scene-port=0",
		)
		if output != "binaural" {
			args = append(args, "--ad-joc-layout=stereo")
		}
		if hrtfPath != "" {
			args = append(args, "--ad-joc-hrtf="+hrtfPath)
		}
	}

	args = append(args, "--", opts.FilePath)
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
	args = append(args, "-f", "adts", "-")
	return args
}

type spatialPipeCmd struct {
	*io.PipeReader
	cancel context.CancelFunc
	closed *atomic.Bool
}

func (c *spatialPipeCmd) Close() error {
	c.closed.Store(true)
	c.cancel()
	return c.PipeReader.Close()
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

	pcmR, pcmW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating pcm pipe: %w", err)
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	mpvArgs := buildSpatialMPVArgs(opts, mPath, "/dev/fd/3")
	ffArgs := buildSpatialFFmpegArgs(opts, "pipe:0", encoder)

	log.Trace(ctx, "Executing spatial mpv+ffmpeg pipeline", "mpv", append([]string{mPath}, mpvArgs...), "ffmpeg", append([]string{ffPath}, ffArgs...))

	pr, pw := io.Pipe()

	mCmd := exec.CommandContext(pipeCtx, mPath, mpvArgs...) // #nosec
	mCmd.ExtraFiles = []*os.File{pcmW}
	mCmd.Stdout = io.Discard
	mpvStderr := &bytes.Buffer{}
	mpvStderrWriter := &limitedWriter{buf: mpvStderr, limit: 4096}
	if log.IsGreaterOrEqualTo(log.LevelTrace) {
		mCmd.Stderr = io.MultiWriter(os.Stderr, mpvStderrWriter)
	} else {
		mCmd.Stderr = mpvStderrWriter
	}

	fCmd := exec.CommandContext(pipeCtx, ffPath, ffArgs...) // #nosec
	fCmd.Stdin = pcmR
	fCmd.Stdout = pw
	ffStderr := &bytes.Buffer{}
	ffStderrWriter := &limitedWriter{buf: ffStderr, limit: 4096}
	if log.IsGreaterOrEqualTo(log.LevelTrace) {
		fCmd.Stderr = io.MultiWriter(os.Stderr, ffStderrWriter)
	} else {
		fCmd.Stderr = ffStderrWriter
	}

	if err := mCmd.Start(); err != nil {
		cancel()
		_ = pcmR.Close()
		_ = pcmW.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, fmt.Errorf("starting mpv: %w", err)
	}
	if err := fCmd.Start(); err != nil {
		cancel()
		_ = pcmR.Close()
		_ = pcmW.Close()
		_ = mCmd.Wait()
		_ = pw.Close()
		_ = pr.Close()
		return nil, fmt.Errorf("starting ffmpeg: %w", err)
	}

	_ = pcmW.Close()
	_ = pcmR.Close()

	closed := &atomic.Bool{}
	go func() {
		mpvDone := make(chan error, 1)
		go func() {
			mpvDone <- mCmd.Wait()
		}()

		ffErr := fCmd.Wait()
		if ffErr != nil {
			cancel()
		}
		mpvErr := <-mpvDone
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
				if s := strings.TrimSpace(mpvStderr.String()); s != "" {
					errMsg += " (mpv: " + s + ")"
				}
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}
		if mpvErr != nil {
			errMsg := fmt.Sprintf("mpv spatial decode failed: %v", mpvErr)
			if s := strings.TrimSpace(mpvStderr.String()); s != "" {
				errMsg += ": " + s
			}
			_ = pw.CloseWithError(errors.New(errMsg))
			return
		}
		_ = pw.Close()
	}()

	return &spatialPipeCmd{
		PipeReader: pr,
		cancel:     cancel,
		closed:     closed,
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

	log.Trace(ctx, "Executing spatial mpv+ffmpeg temp-pcm pipeline", "mpv", append([]string{mPath}, mpvArgs...), "ffmpeg", append([]string{ffPath}, ffArgs...))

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

	return &spatialPipeCmd{
		PipeReader: pr,
		cancel:     cancel,
		closed:     closed,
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
