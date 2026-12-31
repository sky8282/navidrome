package stream

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/core/ffmpeg"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/utils/cache"
	"github.com/navidrome/navidrome/utils/req"
)

type MediaStreamer interface {
	NewStream(ctx context.Context, mf *model.MediaFile, req Request) (*Stream, error)
}

type TranscodingCache cache.FileCache

func NewMediaStreamer(ds model.DataStore, t ffmpeg.FFmpeg, cache TranscodingCache) MediaStreamer {
	return &mediaStreamer{
		ds:         ds,
		transcoder: t,
		cache:      cache,
		limiter:    NewTranscodeLimiter(conf.Server().Transcoding.MaxConcurrent, conf.Server().Transcoding.MaxConcurrentPerUser),
	}
}

const (
	spatialIdleCancelGrace   = 2 * time.Second
	spatialDirectSeekMinSegs = 6
	spatialSeekMaxSkipAhead  = 4
	spatialSeekIdleGrace     = 10 * time.Second
)

var errSpatialCacheMiss = errors.New("spatial transcoding cache miss")

type spatialTranscodeState struct {
	user      string
	key       string
	id        uint64
	createdAt time.Time
	cancel    context.CancelFunc
	produced  *atomic.Int64
	readers   int
	idleTimer *time.Timer
}

type spatialSeekSession struct {
	user       string
	key        string
	id         uint64
	reader     io.ReadCloser
	nextOffset int64
	inUse      bool
	idleTimer  *time.Timer
}

type countingReadCloser struct {
	io.ReadCloser
	counter *atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.counter.Add(int64(n))
	}
	return n, err
}

type spatialReaderCloser struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (c *spatialReaderCloser) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.onClose)
	return err
}

type videoProbeResult struct {
	hasVideo   bool
	audioCodec string
}

type mediaStreamer struct {
	ds              model.DataStore
	transcoder      ffmpeg.FFmpeg
	cache           cache.FileCache
	limiter         TranscodeLimiter
	spatialMu       sync.Mutex
	spatialSeq      uint64
	activeSpatial   map[string]*spatialTranscodeState
	seekSessions    map[string]*spatialSeekSession
	videoProbeCache sync.Map
}

func isVideoContainerSuffix(suffix string) bool {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(suffix), ".")) {
	case "mp4", "m4v", "mov", "mkv", "webm", "avi", "flv", "wmv", "ts", "m2ts", "mpg", "mpeg", "ogv":
		return true
	}
	return false
}

func (ms *mediaStreamer) probeVideoContainer(ctx context.Context, mf *model.MediaFile, filePath string) (bool, string) {
	if mf.MediaType != model.MediaTypeVideo && !isVideoContainerSuffix(mf.Suffix) {
		return false, ""
	}
	cacheKey := mf.ID + "|" + mf.UpdatedAt.Format(time.RFC3339Nano)
	if v, ok := ms.videoProbeCache.Load(cacheKey); ok {
		res := v.(videoProbeResult)
		return res.hasVideo, res.audioCodec
	}
	if !ms.transcoder.IsProbeAvailable() {
		return mf.MediaType == model.MediaTypeVideo, ""
	}
	probed, err := ms.transcoder.ProbeMedia(ctx, filePath)
	if err != nil || probed == nil {
		return mf.MediaType == model.MediaTypeVideo, ""
	}
	res := videoProbeResult{
		hasVideo: probed.VideoCodec != "",
	}
	if !res.hasVideo && probed.Codec != "" {
		res.audioCodec = normalizeProbeCodec(probed.Codec)
	}
	ms.videoProbeCache.Store(cacheKey, res)
	return res.hasVideo, res.audioCodec
}

func (ms *mediaStreamer) acquireSpatialReader(user, key string) {
	ms.spatialMu.Lock()
	defer ms.spatialMu.Unlock()
	if ms.activeSpatial == nil {
		ms.activeSpatial = make(map[string]*spatialTranscodeState)
	}
	st, ok := ms.activeSpatial[key]
	if !ok {
		st = &spatialTranscodeState{user: user, key: key, createdAt: time.Now()}
		ms.activeSpatial[key] = st
	}
	st.readers++
	if st.idleTimer != nil {
		st.idleTimer.Stop()
		st.idleTimer = nil
	}
}

func (ms *mediaStreamer) releaseSpatialReader(key string) {
	ms.spatialMu.Lock()
	st, ok := ms.activeSpatial[key]
	if !ok {
		ms.spatialMu.Unlock()
		return
	}
	if st.readers > 0 {
		st.readers--
	}
	if st.readers > 0 {
		ms.spatialMu.Unlock()
		return
	}
	if st.cancel == nil {
		delete(ms.activeSpatial, key)
		ms.spatialMu.Unlock()
		return
	}
	id := st.id
	if st.idleTimer != nil {
		st.idleTimer.Stop()
	}
	st.idleTimer = time.AfterFunc(spatialIdleCancelGrace, func() {
		ms.spatialMu.Lock()
		cur, exists := ms.activeSpatial[key]
		if !exists || cur.id != id || cur.readers > 0 {
			ms.spatialMu.Unlock()
			return
		}
		cancel := cur.cancel
		delete(ms.activeSpatial, key)
		ms.spatialMu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
	ms.spatialMu.Unlock()
}

func (ms *mediaStreamer) cancelIdleOtherSpatial(user, currentKey string) {
	if user == "" {
		return
	}
	var toCancel []context.CancelFunc
	var toClose []io.ReadCloser
	var activeOthers []*spatialTranscodeState
	ms.spatialMu.Lock()
	for k, st := range ms.activeSpatial {
		if k == currentKey {
			continue
		}
		if st.readers == 0 {
			if st.idleTimer != nil {
				st.idleTimer.Stop()
				st.idleTimer = nil
			}
			if st.cancel != nil {
				toCancel = append(toCancel, st.cancel)
			}
			delete(ms.activeSpatial, k)
			continue
		}
		if st.user == user && st.cancel != nil {
			activeOthers = append(activeOthers, st)
		}
	}
	for len(activeOthers) >= 2 {
		oldestIdx := 0
		for i := 1; i < len(activeOthers); i++ {
			if activeOthers[i].createdAt.Before(activeOthers[oldestIdx].createdAt) {
				oldestIdx = i
			}
		}
		old := activeOthers[oldestIdx]
		activeOthers = append(activeOthers[:oldestIdx], activeOthers[oldestIdx+1:]...)
		if old.idleTimer != nil {
			old.idleTimer.Stop()
			old.idleTimer = nil
		}
		if old.cancel != nil {
			toCancel = append(toCancel, old.cancel)
		}
		delete(ms.activeSpatial, old.key)
	}
	for k, sess := range ms.seekSessions {
		if k == currentKey {
			continue
		}
		if !sess.inUse || sess.user == user {
			if sess.idleTimer != nil {
				sess.idleTimer.Stop()
				sess.idleTimer = nil
			}
			if sess.reader != nil {
				toClose = append(toClose, sess.reader)
			}
			delete(ms.seekSessions, k)
		}
	}
	ms.spatialMu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	for _, rc := range toClose {
		_ = rc.Close()
	}
}

func (ms *mediaStreamer) cancelSpatialNowIfIdle(key string) {
	var cancel context.CancelFunc
	ms.spatialMu.Lock()
	if st, ok := ms.activeSpatial[key]; ok && st.readers == 0 && st.cancel != nil {
		if st.idleTimer != nil {
			st.idleTimer.Stop()
			st.idleTimer = nil
		}
		cancel = st.cancel
		delete(ms.activeSpatial, key)
	}
	ms.spatialMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (ms *mediaStreamer) spatialProducedBytes(key string) (int64, bool) {
	ms.spatialMu.Lock()
	defer ms.spatialMu.Unlock()
	if st, ok := ms.activeSpatial[key]; ok && st.cancel != nil && st.produced != nil {
		return st.produced.Load(), true
	}
	return 0, false
}

func (ms *mediaStreamer) hasMatchingSeekSession(key string, start, stride int64) bool {
	ms.spatialMu.Lock()
	defer ms.spatialMu.Unlock()
	sess := ms.seekSessions[key]
	return sess != nil && !sess.inUse && start >= sess.nextOffset && start-sess.nextOffset <= stride*spatialSeekMaxSkipAhead
}

func (ms *mediaStreamer) cancelSeekSession(key string) {
	var reader io.ReadCloser
	ms.spatialMu.Lock()
	if sess, ok := ms.seekSessions[key]; ok {
		if sess.idleTimer != nil {
			sess.idleTimer.Stop()
			sess.idleTimer = nil
		}
		reader = sess.reader
		delete(ms.seekSessions, key)
	}
	ms.spatialMu.Unlock()
	if reader != nil {
		_ = reader.Close()
	}
}

func (ms *mediaStreamer) acquireSeekSession(ctx context.Context, user, key string, job *streamJob, start, headerSize, stride int64) (*spatialSeekSession, int64, error) {
	var toClose []io.ReadCloser
	ms.spatialMu.Lock()
	if sess, ok := ms.seekSessions[key]; ok {
		if !sess.inUse && start >= sess.nextOffset && start-sess.nextOffset <= stride*spatialSeekMaxSkipAhead {
			if sess.idleTimer != nil {
				sess.idleTimer.Stop()
				sess.idleTimer = nil
			}
			sess.inUse = true
			skip := start - sess.nextOffset
			ms.spatialMu.Unlock()
			return sess, skip, nil
		}
		if sess.idleTimer != nil {
			sess.idleTimer.Stop()
			sess.idleTimer = nil
		}
		if sess.reader != nil {
			toClose = append(toClose, sess.reader)
		}
		delete(ms.seekSessions, key)
	}
	for k, sess := range ms.seekSessions {
		if k != key && (!sess.inUse || (user != "" && sess.user == user)) {
			if sess.idleTimer != nil {
				sess.idleTimer.Stop()
				sess.idleTimer = nil
			}
			if sess.reader != nil {
				toClose = append(toClose, sess.reader)
			}
			delete(ms.seekSessions, k)
		}
	}
	ms.spatialMu.Unlock()
	for _, rc := range toClose {
		_ = rc.Close()
	}

	command := LookupTranscodeCommand(ctx, ms.ds, job.format)
	release, err := ms.limiter.Acquire(ctx, limiterKey(ctx))
	if err != nil {
		return nil, 0, err
	}
	transcodingCtx, cancel := context.WithTimeout(request.AddValues(context.Background(), ctx), 5*time.Minute)

	rel := start - headerSize
	segIdx := rel / stride
	intraOffset := rel % stride
	startSec := float64(max(job.offset, 0)) + float64(segIdx)*49152.0/48000.0

	out, err := ms.transcoder.Transcode(transcodingCtx, ffmpeg.TranscodeOptions{
		Command:          command,
		Format:           job.format,
		FilePath:         job.filePath,
		SourceCodec:      job.sourceCodec,
		BitRate:          job.bitRate,
		SampleRate:       job.sampleRate,
		BitDepth:         job.bitDepth,
		Channels:         job.channels,
		Offset:           job.offset,
		Duration:         job.mf.Duration,
		SpatialStartSec:  startSec,
		SpatialSkipHead:  true,
		SpatialSeqOffset: uint32(segIdx),
	})
	if err != nil {
		cancel()
		release()
		return nil, 0, err
	}

	wrapped := &releasingReadCloser{
		ReadCloser: out,
		release: func() {
			cancel()
			release()
		},
	}

	var replaced io.ReadCloser
	ms.spatialMu.Lock()
	if ms.seekSessions == nil {
		ms.seekSessions = make(map[string]*spatialSeekSession)
	}
	if prev, ok := ms.seekSessions[key]; ok {
		if prev.idleTimer != nil {
			prev.idleTimer.Stop()
			prev.idleTimer = nil
		}
		replaced = prev.reader
	}
	ms.spatialSeq++
	sess := &spatialSeekSession{
		user:       user,
		key:        key,
		id:         ms.spatialSeq,
		reader:     wrapped,
		nextOffset: headerSize + segIdx*stride,
		inUse:      true,
	}
	ms.seekSessions[key] = sess
	ms.spatialMu.Unlock()
	if replaced != nil {
		_ = replaced.Close()
	}
	return sess, intraOffset, nil
}

func (ms *mediaStreamer) parkSeekSession(sess *spatialSeekSession) {
	ms.spatialMu.Lock()
	if cur, ok := ms.seekSessions[sess.key]; ok && cur == sess {
		sess.inUse = false
		id := sess.id
		if sess.idleTimer != nil {
			sess.idleTimer.Stop()
		}
		sess.idleTimer = time.AfterFunc(spatialSeekIdleGrace, func() {
			ms.expireSeekSession(sess.key, id)
		})
		ms.spatialMu.Unlock()
		return
	}
	ms.spatialMu.Unlock()
	_ = sess.reader.Close()
}

func (ms *mediaStreamer) expireSeekSession(key string, id uint64) {
	var reader io.ReadCloser
	ms.spatialMu.Lock()
	if cur, ok := ms.seekSessions[key]; ok && cur.id == id && !cur.inUse {
		reader = cur.reader
		delete(ms.seekSessions, key)
	}
	ms.spatialMu.Unlock()
	if reader != nil {
		_ = reader.Close()
	}
}

func (ms *mediaStreamer) closeSeekSession(sess *spatialSeekSession) {
	ms.spatialMu.Lock()
	if cur, ok := ms.seekSessions[sess.key]; ok && cur == sess {
		if cur.idleTimer != nil {
			cur.idleTimer.Stop()
			cur.idleTimer = nil
		}
		delete(ms.seekSessions, sess.key)
	}
	ms.spatialMu.Unlock()
	_ = sess.reader.Close()
}

func (ms *mediaStreamer) registerSpatial(user, key string, cancel context.CancelFunc) (uint64, *atomic.Int64) {
	ms.spatialMu.Lock()
	if ms.activeSpatial == nil {
		ms.activeSpatial = make(map[string]*spatialTranscodeState)
	}
	ms.spatialSeq++
	id := ms.spatialSeq
	produced := &atomic.Int64{}
	st, ok := ms.activeSpatial[key]
	if !ok {
		st = &spatialTranscodeState{user: user, key: key, createdAt: time.Now()}
		ms.activeSpatial[key] = st
	}
	st.user = user
	st.id = id
	st.cancel = cancel
	st.produced = produced
	if st.idleTimer != nil {
		st.idleTimer.Stop()
		st.idleTimer = nil
	}
	ms.spatialMu.Unlock()
	return id, produced
}

func (ms *mediaStreamer) unregisterSpatial(key string, id uint64) {
	if id == 0 {
		return
	}
	ms.spatialMu.Lock()
	if st, ok := ms.activeSpatial[key]; ok && st.id == id {
		if st.idleTimer != nil {
			st.idleTimer.Stop()
			st.idleTimer = nil
		}
		st.cancel = nil
		st.produced = nil
		st.id = 0
		if st.readers == 0 {
			delete(ms.activeSpatial, key)
		}
	}
	ms.spatialMu.Unlock()
}

type streamJob struct {
	ms             *mediaStreamer
	mf             *model.MediaFile
	filePath       string
	sourceCodec    string
	format         string
	bitRate        int
	sampleRate     int
	bitDepth       int
	channels       int
	offset         int
	probeCacheOnly bool
}

func isNativeSpatialClient(ctx context.Context) bool {
	if p, ok := request.PlayerFrom(ctx); ok {
		client := strings.ToLower(strings.TrimSpace(p.Client))
		ua := strings.ToLower(p.UserAgent)
		if strings.Contains(client, "feishin") || strings.Contains(ua, "feishin") ||
			strings.Contains(client, "mpv") || strings.Contains(ua, "mpv") {
			return true
		}
	}
	return false
}

func spatialMPVArgsHash(raw string) string {
	cleaned := ffmpeg.ParseSpatialMPVArgs(raw)
	if len(cleaned) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(cleaned, "\x00")))
	return fmt.Sprintf("%x", sum[:6])
}

func (j *streamJob) Key() string {
	base := fmt.Sprintf("%s.%s.%d.%d.%d.%d.%s.%d", j.mf.ID, j.mf.UpdatedAt.Format(time.RFC3339Nano), j.bitRate, j.sampleRate, j.bitDepth, j.channels, j.format, j.offset)
	if ffmpeg.IsSpatialMPVAvailable() && isSpatialToAAC(j.sourceCodec, j.format) {
		cfg := conf.Server().Transcoding
		hrtfName := "builtin"
		if cfg.SpatialHRTF != "" {
			hrtfName = filepath.Base(cfg.SpatialHRTF)
		}
		key := fmt.Sprintf("%s.spatial.fmp4m4a.%s.%s.%s.%d.%s", base, cfg.SpatialOutput, cfg.SpatialEngine, cfg.SpatialMode, cfg.SpatialDialogueEnhancement, hrtfName)
		if argsHash := spatialMPVArgsHash(cfg.SpatialMPVArgs); argsHash != "" {
			key += ".args." + argsHash
		}
		return key
	}
	return base
}

func (ms *mediaStreamer) NewStream(ctx context.Context, mf *model.MediaFile, req Request) (*Stream, error) {
	var format string
	var bitRate int
	var cached bool
	defer func() {
		log.Info(ctx, "Streaming file", "title", mf.Title, "artist", mf.Artist, "format", format, "cached", cached,
			"bitRate", bitRate, "sampleRate", req.SampleRate, "bitDepth", req.BitDepth, "channels", req.Channels,
			"user", userName(ctx), "transcoding", format != "raw",
			"originalFormat", mf.Suffix, "originalBitRate", mf.BitRate)
	}()

	format = req.Format
	bitRate = req.BitRate
	if format == "" || format == "raw" {
		format = "raw"
		bitRate = 0
	}
	s := &Stream{ctx: ctx, mf: mf, format: format, bitRate: bitRate, offset: req.Offset}
	filePath := mf.AbsolutePath()

	hasVideo, probedVideoAudioCodec := ms.probeVideoContainer(ctx, mf, filePath)
	if hasVideo {
		format = "raw"
		bitRate = 0
		s.format = format
		s.bitRate = 0
	}

	spatialMPVReady := isSpatialMPVActive() && ffmpeg.IsSpatialMPVAvailable()
	nativeSpatial := isNativeSpatialClient(ctx)
	sourceCodec := mf.AudioCodec()
	if !hasVideo {
		if probedVideoAudioCodec != "" {
			sourceCodec = probedVideoAudioCodec
		} else if probe, _ := parseProbeData(mf.ProbeData); probe != nil && probe.Codec != "" {
			sourceCodec = normalizeProbeCodec(probe.Codec)
		} else if mf.ProbeData == "" && isSpatialContainerSuffix(mf.Suffix) && ms.transcoder.IsProbeAvailable() &&
			(format != "raw" || (!nativeSpatial && spatialMPVReady)) {
			if probed, err := ms.transcoder.ProbeAudioStream(ctx, filePath); err == nil && probed != nil {
				if data, mErr := json.Marshal(probed); mErr == nil {
					mf.ProbeData = string(data)
					_ = ms.ds.MediaFile().UpdateProbeData(ctx, mf.ID, mf.ProbeData)
				}
				if probed.Codec != "" {
					sourceCodec = normalizeProbeCodec(probed.Codec)
				}
			}
		}

		if !spatialMPVReady && ffmpeg.IsSpatialCodec(sourceCodec) {
			format = "raw"
			bitRate = 0
			s.format = format
			s.bitRate = 0
		} else if format == "raw" && !nativeSpatial && spatialMPVReady && isSpatialToAAC(sourceCodec, "aac") {
			format = "aac"
			s.format = format
			bitRate = req.BitRate
		}
	}

	if format == "raw" {
		ms.cancelIdleOtherSpatial(userName(ctx), "")
		log.Debug(ctx, "Streaming RAW file", "id", mf.ID, "path", filePath,
			"requestBitrate", req.BitRate, "requestFormat", req.Format, "requestOffset", req.Offset,
			"originalBitrate", mf.BitRate, "originalFormat", mf.Suffix,
			"selectedBitrate", bitRate, "selectedFormat", format)
		f, err := os.Open(filePath)
		if err != nil {
			return nil, err
		}
		s.ReadCloser = f
		s.Seeker = f
		s.format = mf.Suffix
		return s, nil
	}

	channels := req.Channels
	sampleRate := req.SampleRate
	isSpatial := spatialMPVReady && isSpatialToAAC(sourceCodec, format)
	if isSpatial {
		if bitRate <= 0 {
			bitRate = lookupDefaultBitrate(ctx, ms.ds, format)
			if bitRate <= 0 {
				bitRate = 256
			}
			s.bitRate = bitRate
		}
		if channels == 0 || channels > 2 {
			channels = 2
		}
		if sampleRate == 0 {
			sampleRate = 48000
		}
	}
	job := &streamJob{
		ms:          ms,
		mf:          mf,
		filePath:    filePath,
		sourceCodec: sourceCodec,
		format:      format,
		bitRate:     bitRate,
		sampleRate:  sampleRate,
		bitDepth:    req.BitDepth,
		channels:    channels,
		offset:      req.Offset,
	}
	spatialUser := userName(ctx)
	jobKey := job.Key()
	ms.cancelIdleOtherSpatial(spatialUser, jobKey)
	if isSpatial {
		probeJob := *job
		probeJob.probeCacheOnly = true
		ms.acquireSpatialReader(spatialUser, jobKey)
		r, err := ms.cache.Get(ctx, &probeJob)
		if err != nil {
			ms.releaseSpatialReader(jobKey)
			if !errors.Is(err, errSpatialCacheMiss) {
				if !errors.Is(err, ErrTooManyTranscodes) {
					log.Error(ctx, "Error accessing transcoding cache", "id", mf.ID, err)
				}
				return nil, err
			}
			s.spatialJob = job
			s.spatialUser = spatialUser
			s.spatialKey = jobKey
			s.format = "m4a"
		} else {
			cached = r.Cached
			if r.Seeker == nil {
				s.ReadCloser = &spatialReaderCloser{
					ReadCloser: r,
					onClose: func() {
						ms.releaseSpatialReader(jobKey)
					},
				}
				s.spatialJob = job
				s.spatialUser = spatialUser
				s.spatialKey = jobKey
			} else {
				ms.releaseSpatialReader(jobKey)
				s.ReadCloser = r
			}
			s.Seeker = r.Seeker
			s.format = "m4a"
		}
	} else {
		r, err := ms.cache.Get(ctx, job)
		if err != nil {
			if !errors.Is(err, ErrTooManyTranscodes) {
				log.Error(ctx, "Error accessing transcoding cache", "id", mf.ID, err)
			}
			return nil, err
		}
		cached = r.Cached

		if r.Seeker == nil && shouldMaterializeSeekable(format, mf.Duration) {
			seekable, mErr := materializeSeekableStream(r, format)
			if mErr != nil {
				_ = r.Close()
				log.Error(ctx, "Error materializing seekable transcoded stream", "id", mf.ID, mErr)
				return nil, mErr
			}
			_ = r.Close()
			s.ReadCloser = seekable
			s.Seeker = seekable
		} else {
			s.ReadCloser = r
			s.Seeker = r.Seeker
		}
	}

	log.Debug(ctx, "Streaming TRANSCODED file", "id", mf.ID, "path", filePath,
		"requestBitrate", req.BitRate, "requestFormat", req.Format, "requestOffset", req.Offset,
		"originalBitrate", mf.BitRate, "originalFormat", mf.Suffix,
		"selectedBitrate", bitRate, "selectedFormat", format, "cached", cached, "seekable", s.Seekable())

	return s, nil
}

const maxMaterializeDurationSec = 1800

func shouldMaterializeSeekable(format string, duration float32) bool {
	if !strings.EqualFold(format, "aac") {
		return false
	}
	return duration <= 0 || duration <= maxMaterializeDurationSec
}

type tempFileStream struct {
	*os.File
	path string
}

func (t *tempFileStream) Close() error {
	err := t.File.Close()
	_ = os.Remove(t.path)
	return err
}

func materializeSeekableStream(src io.Reader, format string) (*tempFileStream, error) {
	tmpFile, err := os.CreateTemp("", "nd-transcode-*."+strings.ToLower(format))
	if err != nil {
		return nil, err
	}
	tmpPath := tmpFile.Name()
	if _, err := io.Copy(tmpFile, src); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return &tempFileStream{File: tmpFile, path: tmpPath}, nil
}

type Stream struct {
	ctx         context.Context
	mf          *model.MediaFile
	bitRate     int
	format      string
	offset      int
	spatialJob  *streamJob
	spatialUser string
	spatialKey  string
	io.ReadCloser
	io.Seeker
}

func (s *Stream) Read(p []byte) (int, error) {
	if s.ReadCloser == nil {
		if err := s.ensureSpatialCacheReader(s.ctx); err != nil {
			return 0, err
		}
	}
	return s.ReadCloser.Read(p)
}

func (s *Stream) Close() error {
	if s.ReadCloser == nil {
		return nil
	}
	rc := s.ReadCloser
	s.ReadCloser = nil
	return rc.Close()
}

func (s *Stream) ensureSpatialCacheReader(ctx context.Context) error {
	if s.ReadCloser != nil {
		return nil
	}
	if s.spatialJob == nil {
		return io.EOF
	}
	ms := s.spatialJob.ms
	ms.cancelSeekSession(s.spatialKey)
	ms.acquireSpatialReader(s.spatialUser, s.spatialKey)
	r, err := ms.cache.Get(ctx, s.spatialJob)
	if errors.Is(err, errSpatialCacheMiss) {
		r, err = ms.cache.Get(ctx, s.spatialJob)
	}
	if err != nil {
		ms.releaseSpatialReader(s.spatialKey)
		if !errors.Is(err, ErrTooManyTranscodes) {
			log.Error(ctx, "Error accessing transcoding cache", "id", s.mf.ID, err)
		}
		return err
	}
	if r.Seeker == nil {
		s.ReadCloser = &spatialReaderCloser{
			ReadCloser: r,
			onClose: func() {
				ms.releaseSpatialReader(s.spatialKey)
			},
		}
	} else {
		ms.releaseSpatialReader(s.spatialKey)
		s.ReadCloser = r
		s.Seeker = r.Seeker
	}
	return nil
}

func (s *Stream) Seekable() bool    { return s.Seeker != nil }
func (s *Stream) Duration() float32 { return s.mf.Duration }
func (s *Stream) ContentType() string {
	if s.format == "m4a" {
		return "audio/mp4"
	}
	if s.format == "aac" {
		return "audio/aac"
	}
	return mime.TypeByExtension("." + s.format)
}
func (s *Stream) Name() string       { return s.mf.Title + "." + s.format }
func (s *Stream) ModTime() time.Time { return s.mf.UpdatedAt }

func (s *Stream) EstimatedContentLength() int64 {
	remaining := max(float64(s.mf.Duration)-float64(max(s.offset, 0)), 0)
	return int64(remaining * float64(s.bitRate) * 1000 / 8)
}

func (s *Stream) fmp4Layout() (int64, int64, int64, int64, bool) {
	remaining := float64(s.mf.Duration - float32(max(s.offset, 0)))
	if remaining <= 0 || s.bitRate <= 0 {
		return 0, 0, 0, 0, false
	}
	stride := int64(math.Ceil(float64(s.bitRate)*128.0*1.20)) + 1024
	if stride < 8192 {
		stride = 8192
	}
	stride = (stride + 15) &^ 15
	totalSamples := int64(math.Round(remaining * 48000))
	segCount := max((totalSamples+49152-1)/49152, 1)
	if segCount > math.MaxUint16 {
		segCount = math.MaxUint16
	}
	sidxSize := 40 + 12*segCount
	headerSize := 2048 + sidxSize
	total := headerSize + segCount*stride
	return headerSize, stride, segCount, total, true
}

func (s *Stream) estimatedFMP4Size() int64 {
	_, _, _, total, ok := s.fmp4Layout()
	if !ok {
		return 0
	}
	return total
}

func (s *Stream) shouldDirectSeek(start, headerSize, stride int64) bool {
	if s.spatialJob == nil || s.spatialJob.sampleRate != 48000 || start < headerSize || stride <= 0 {
		return false
	}
	ms := s.spatialJob.ms
	if ms.hasMatchingSeekSession(s.spatialKey, start, stride) {
		return true
	}
	segIdx := (start - headerSize) / stride
	if segIdx < spatialDirectSeekMinSegs {
		return false
	}
	if produced, active := ms.spatialProducedBytes(s.spatialKey); active && start <= produced+stride*spatialDirectSeekMinSegs {
		return false
	}
	return true
}

func (s *Stream) serveDirectSeekFMP4Range(ctx context.Context, w http.ResponseWriter, r *http.Request, start, end, total, headerSize, stride int64) (int64, error) {
	want := end - start + 1
	id := s.mf.ID
	rc := http.NewResponseController(w)
	startedAt := time.Now()
	ms := s.spatialJob.ms

	sess, skipBytes, err := ms.acquireSeekSession(ctx, s.spatialUser, s.spatialKey, s.spatialJob, start, headerSize, stride)
	if err != nil {
		log.Error(ctx, "Error starting direct seek spatial stream", "id", id, "start", start, err)
		return 0, fmt.Errorf("starting direct seek stream: %w", err)
	}
	parked := false
	defer func() {
		if !parked {
			ms.closeSeekSession(sess)
		}
	}()

	if skipBytes > 0 {
		skipped, sErr := io.CopyN(io.Discard, sess.reader, skipBytes)
		sess.nextOffset += skipped
		if sErr != nil && sErr != io.EOF {
			log.Error(ctx, "Error skipping direct seek stream to range start", "id", id, "start", start, sErr)
			return 0, fmt.Errorf("skipping direct seek stream: %w", sErr)
		}
		if skipped < skipBytes {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Type", s.ContentType())
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
			w.Header().Set("Cache-Control", "no-cache, no-transform")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusPartialContent)
			n, pErr := io.CopyN(w, zeroReader{}, want)
			_ = rc.Flush()
			if pErr != nil {
				panic(http.ErrAbortHandler)
			}
			return n, nil
		}
	}

	buf := make([]byte, 32*1024)
	firstLen := int(min(int64(len(buf)), want))
	nr, rErr := sess.reader.Read(buf[:firstLen])
	sess.nextOffset += int64(nr)
	if nr == 0 {
		if rErr != nil && rErr != io.EOF {
			log.Error(ctx, "Error reading direct seek spatial stream", "id", id, rErr)
			return 0, fmt.Errorf("sending direct seek stream: %w", rErr)
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", s.ContentType())
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusPartialContent)
		pad, padErr := writeMP4FreePadding(w, want)
		_ = rc.Flush()
		if padErr != nil {
			panic(http.ErrAbortHandler)
		}
		return pad, nil
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", s.ContentType())
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusPartialContent)

	var c int64
	nw, wErr := w.Write(buf[:nr])
	if nw > 0 {
		c += int64(nw)
		_ = rc.Flush()
		log.Debug(ctx, "Direct seek fMP4 first chunk flushed", "id", id, "range", r.Header.Get("Range"), "firstBytes", nw, "total", total, "ttfb", time.Since(startedAt))
	}
	if wErr != nil || nr != nw {
		panic(http.ErrAbortHandler)
	}
	if rErr != nil && rErr != io.EOF {
		log.Error(ctx, "Error sending direct seek spatial stream", "id", id, rErr)
		panic(http.ErrAbortHandler)
	}

	eof := rErr == io.EOF
	for c < want && !eof {
		toRead := int(min(int64(len(buf)), want-c))
		n, err := sess.reader.Read(buf[:toRead])
		if n > 0 {
			sess.nextOffset += int64(n)
			wn, wErr := w.Write(buf[:n])
			if wn > 0 {
				c += int64(wn)
				_ = rc.Flush()
			}
			if wErr != nil || n != wn {
				panic(http.ErrAbortHandler)
			}
		}
		if err != nil {
			if err == io.EOF {
				eof = true
				break
			}
			log.Error(ctx, "Error sending direct seek spatial stream", "id", id, err)
			panic(http.ErrAbortHandler)
		}
	}

	if c < want {
		pad, padErr := writeMP4FreePadding(w, want-c)
		c += pad
		_ = rc.Flush()
		if padErr != nil {
			panic(http.ErrAbortHandler)
		}
	}

	if !eof && c == want && end < total-1 {
		parked = true
		ms.parkSeekSession(sess)
	}

	log.Debug(ctx, "Direct seek fMP4 range completed", "id", id, "sentBytes", c, "elapsed", time.Since(startedAt))
	return c, nil
}

func parseSingleByteRange(rangeHeader string, total int64) (int64, int64, bool) {
	trimmed := strings.TrimSpace(rangeHeader)
	if total <= 0 || len(trimmed) < 6 || !strings.EqualFold(trimmed[:6], "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(trimmed[6:])
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	startStr, endStr, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false
	}
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	if startStr == "" {
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		return max(total-suffix, 0), total - 1, true
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 || start >= total {
		return 0, 0, false
	}
	if endStr == "" {
		return start, total - 1, true
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= total {
		end = total - 1
	}
	return start, end, true
}

func writeMP4FreePadding(w http.ResponseWriter, gap int64) (int64, error) {
	if gap <= 0 {
		return 0, nil
	}
	var written int64
	if gap >= 8 && gap <= math.MaxUint32 {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(gap))
		copy(hdr[4:8], "free")
		nw, err := w.Write(hdr[:])
		written += int64(nw)
		if err != nil {
			return written, err
		}
		gap -= 8
	}
	if gap > 0 {
		n, err := io.CopyN(w, zeroReader{}, gap)
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (s *Stream) serveLiveFMP4Range(ctx context.Context, w http.ResponseWriter, r *http.Request, total int64) (int64, error) {
	start, end, ok := parseSingleByteRange(r.Header.Get("Range"), total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		http.Error(w, http.StatusText(http.StatusRequestedRangeNotSatisfiable), http.StatusRequestedRangeNotSatisfiable)
		return -1, nil
	}

	want := end - start + 1
	id := s.mf.ID
	rc := http.NewResponseController(w)
	startedAt := time.Now()
	log.Debug(ctx, "Live fMP4 range requested", "id", id, "range", r.Header.Get("Range"), "start", start, "end", end, "total", total)

	if start > 0 && total-start <= 256 {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", s.ContentType())
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusPartialContent)
		n, err := io.CopyN(w, zeroReader{}, want)
		_ = rc.Flush()
		log.Debug(ctx, "Live fMP4 tail probe served with zero padding", "id", id, "start", start, "end", end, "total", total, "sentBytes", n, "elapsed", time.Since(startedAt))
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		return n, nil
	}

	if headerSize, stride, _, _, layoutOK := s.fmp4Layout(); layoutOK && s.shouldDirectSeek(start, headerSize, stride) {
		if s.ReadCloser != nil {
			_ = s.Close()
			s.spatialJob.ms.cancelSpatialNowIfIdle(s.spatialKey)
		}
		return s.serveDirectSeekFMP4Range(ctx, w, r, start, end, total, headerSize, stride)
	}

	if s.ReadCloser == nil {
		if err := s.ensureSpatialCacheReader(ctx); err != nil {
			return 0, err
		}
		if s.Seekable() {
			if ct := s.ContentType(); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			http.ServeContent(w, r, s.Name(), s.ModTime(), s)
			return -1, nil
		}
	}

	if start > 0 {
		skipped, err := io.CopyN(io.Discard, s, start)
		if err != nil && err != io.EOF {
			log.Error(ctx, "Error skipping live transcoded stream to range start", "id", id, "start", start, err)
			return 0, fmt.Errorf("skipping transcoded file: %w", err)
		}
		if skipped < start {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Type", s.ContentType())
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
			w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
			w.Header().Set("Cache-Control", "no-cache, no-transform")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusPartialContent)
			n, err := io.CopyN(w, zeroReader{}, want)
			_ = rc.Flush()
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			return n, nil
		}
	}

	buf := make([]byte, 32*1024)
	firstLen := int(min(int64(len(buf)), want))
	nr, rErr := s.Read(buf[:firstLen])
	if nr == 0 {
		if rErr != nil && rErr != io.EOF {
			log.Error(ctx, "Error reading live transcoded stream", "id", id, rErr)
			return 0, fmt.Errorf("sending transcoded file: %w", rErr)
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", s.ContentType())
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusPartialContent)
		pad, padErr := writeMP4FreePadding(w, want)
		_ = rc.Flush()
		if padErr != nil {
			panic(http.ErrAbortHandler)
		}
		return pad, nil
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", s.ContentType())
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusPartialContent)

	var c int64
	nw, wErr := w.Write(buf[:nr])
	if nw > 0 {
		c += int64(nw)
		_ = rc.Flush()
		log.Debug(ctx, "Live fMP4 first chunk flushed", "id", id, "range", r.Header.Get("Range"), "firstBytes", nw, "total", total, "ttfb", time.Since(startedAt))
	}
	if wErr != nil || nr != nw {
		panic(http.ErrAbortHandler)
	}
	if rErr != nil && rErr != io.EOF {
		log.Error(ctx, "Error sending live transcoded file", "id", id, rErr)
		panic(http.ErrAbortHandler)
	}

	eof := rErr == io.EOF
	logged64K := c >= 64*1024
	logged512K := c >= 512*1024
	for c < want && !eof {
		toRead := int(min(int64(len(buf)), want-c))
		n, err := s.Read(buf[:toRead])
		if n > 0 {
			wn, wErr := w.Write(buf[:n])
			if wn > 0 {
				c += int64(wn)
				_ = rc.Flush()
				if !logged64K && c >= 64*1024 {
					logged64K = true
					log.Debug(ctx, "Live fMP4 milestone", "id", id, "milestone", "64KB", "sentBytes", c, "elapsed", time.Since(startedAt))
				}
				if !logged512K && c >= 512*1024 {
					logged512K = true
					log.Debug(ctx, "Live fMP4 milestone", "id", id, "milestone", "512KB", "sentBytes", c, "elapsed", time.Since(startedAt))
				}
			}
			if wErr != nil || n != wn {
				panic(http.ErrAbortHandler)
			}
		}
		if err != nil {
			if err == io.EOF {
				eof = true
				break
			}
			log.Error(ctx, "Error sending live transcoded file", "id", id, err)
			panic(http.ErrAbortHandler)
		}
	}

	if c < want {
		pad, padErr := writeMP4FreePadding(w, want-c)
		c += pad
		_ = rc.Flush()
		if padErr != nil {
			panic(http.ErrAbortHandler)
		}
	}

	log.Debug(ctx, "Live fMP4 range completed", "id", id, "sentBytes", c, "elapsed", time.Since(startedAt))
	return c, nil
}

func (s *Stream) Serve(ctx context.Context, w http.ResponseWriter, r *http.Request) (int64, error) {
	if s.Seekable() {
		if ct := s.ContentType(); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		http.ServeContent(w, r, s.Name(), s.ModTime(), s)
		return -1, nil
	}

	if s.format == "m4a" {
		if total := s.estimatedFMP4Size(); total > 0 {
			if r.Method == http.MethodHead {
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Type", s.ContentType())
				w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
				w.Header().Set("Cache-Control", "no-cache, no-transform")
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(http.StatusOK)
				return -1, nil
			}
			if r.Header.Get("Range") != "" {
				return s.serveLiveFMP4Range(ctx, w, r, total)
			}
		}
	}

	w.Header().Set("Accept-Ranges", "none")
	w.Header().Set("Content-Type", s.ContentType())
	w.Header().Set("X-Accel-Buffering", "no")

	var limit int64
	if req.Params(r).BoolOr("estimateContentLength", false) {
		length := s.EstimatedContentLength()
		if s.format == "m4a" {
			if fmp4Len := s.estimatedFMP4Size(); fmp4Len > 0 {
				length = fmp4Len
			}
		}
		if conf.Server().DevMatchEstimatedContentLength {
			limit = length
		}
		if length > 0 {
			log.Trace(ctx, "Estimated content-length", "contentLength", length)
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		}
	}

	if r.Method == http.MethodHead {
		if s.ReadCloser != nil {
			go func() { _, _ = io.Copy(io.Discard, s) }()
		}
		return -1, nil
	}

	if s.ReadCloser == nil {
		if err := s.ensureSpatialCacheReader(ctx); err != nil {
			return 0, err
		}
		if s.Seekable() {
			if ct := s.ContentType(); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			http.ServeContent(w, r, s.Name(), s.ModTime(), s)
			return -1, nil
		}
	}

	var src io.Reader = s
	if limit > 0 {
		src = io.LimitReader(s, limit)
	}

	id := s.mf.ID
	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	var c int64
	var err error
	for {
		nr, rErr := src.Read(buf)
		if nr > 0 {
			nw, wErr := w.Write(buf[:nr])
			if nw > 0 {
				c += int64(nw)
				_ = rc.Flush()
			}
			if wErr != nil {
				err = wErr
				break
			}
			if nr != nw {
				err = io.ErrShortWrite
				break
			}
		}
		if rErr != nil {
			if rErr != io.EOF {
				err = rErr
			}
			break
		}
	}
	if err != nil {
		log.Error(ctx, "Error sending transcoded file", "id", id, err)
		if c == 0 {
			w.Header().Del("Content-Length")
			return 0, fmt.Errorf("sending transcoded file: %w", err)
		}
		// The 200 is already sent, so dropping the connection is the only way to say "truncated".
		panic(http.ErrAbortHandler)
	}
	if c == 0 {
		// Nothing is sent yet, so drop the estimate instead of padding a body that holds no audio.
		w.Header().Del("Content-Length")
		log.Error(ctx, "Transcoding returned empty output, ffmpeg may have failed. "+
			"Check that ffmpeg supports the requested codec. Enable Trace logging for ffmpeg stderr details",
			"id", id, "format", s.ContentType())
		return 0, nil
	}
	switch {
	case c < limit:
		padding, err := io.CopyN(w, zeroReader{}, limit-c)
		if err != nil {
			log.Debug(ctx, "Error padding transcoded file to the estimated length", "id", id, err)
		}
		c += padding
	case limit > 0:
		// The body is complete. Send it now, then read the rest, so a transcode tied to this request
		// can finish and complete its cache entry. That only holds while the client keeps the
		// connection open: a hang-up cancels the request, and cutBytes is then a lower bound.
		_ = http.NewResponseController(w).Flush()
		if cut, _ := io.Copy(io.Discard, s); cut > 0 {
			log.Warn(ctx, "Transcoded output is longer than the estimated length, the end of the file was cut",
				"id", id, "estimatedLength", limit, "cutBytes", cut)
		}
	}
	log.Trace(ctx, "Success sending transcoded file", "id", id, "size", c)
	return c, nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// NewStream creates a non-seekable Stream from the given components.
func NewStream(mf *model.MediaFile, format string, bitRate int, r io.ReadCloser) *Stream {
	return &Stream{
		ctx:        context.Background(),
		mf:         mf,
		format:     format,
		bitRate:    bitRate,
		ReadCloser: r,
	}
}

var (
	onceTranscodingCache     sync.Once
	instanceTranscodingCache TranscodingCache
)

func GetTranscodingCache() TranscodingCache {
	onceTranscodingCache.Do(func() {
		instanceTranscodingCache = NewTranscodingCache()
	})
	return instanceTranscodingCache
}

func NewTranscodingCache() TranscodingCache {
	return cache.NewFileCache("Transcoding", conf.Server().TranscodingCacheSize,
		consts.TranscodingCacheDir, consts.DefaultTranscodingCacheMaxItems,
		func(ctx context.Context, arg cache.Item) (io.Reader, error) {
			job := arg.(*streamJob)
			if job.probeCacheOnly {
				return nil, errSpatialCacheMiss
			}
			command := LookupTranscodeCommand(ctx, job.ms.ds, job.format)
			if command == "" {
				log.Error(ctx, "No transcoding command available", "format", job.format)
				return nil, os.ErrInvalid
			}

			release, err := job.ms.limiter.Acquire(ctx, limiterKey(ctx))
			if err != nil {
				log.Warn(ctx, "Refusing transcode: concurrent transcode limit reached",
					"id", job.mf.ID, "user", userName(ctx),
					"maxConcurrent", conf.Server().Transcoding.MaxConcurrent,
					"maxPerUser", conf.Server().Transcoding.MaxConcurrentPerUser)
				return nil, err
			}

			var transcodingCtx context.Context
			var cancelTranscode context.CancelFunc
			var spatialID uint64
			var spatialProduced *atomic.Int64
			spatialUser := userName(ctx)
			spatialKey := job.Key()
			isSpatial := ffmpeg.IsSpatialMPVAvailable() && isSpatialToAAC(job.sourceCodec, job.format)
			if job.ms.limiter.Enabled() || (conf.Server().Transcoding.EnableCancellation && !isSpatial) {
				transcodingCtx = ctx
			} else {
				transcodingCtx, cancelTranscode = context.WithTimeout(request.AddValues(context.Background(), ctx), 5*time.Minute)
				if isSpatial {
					spatialID, spatialProduced = job.ms.registerSpatial(spatialUser, spatialKey, cancelTranscode)
				}
			}
			origRelease := release
			release = func() {
				if spatialID != 0 {
					job.ms.unregisterSpatial(spatialKey, spatialID)
				}
				if cancelTranscode != nil {
					cancelTranscode()
				}
				origRelease()
			}

			out, err := job.ms.transcoder.Transcode(transcodingCtx, ffmpeg.TranscodeOptions{
				Command:     command,
				Format:      job.format,
				FilePath:    job.filePath,
				SourceCodec: job.sourceCodec,
				BitRate:     job.bitRate,
				SampleRate:  job.sampleRate,
				BitDepth:    job.bitDepth,
				Channels:    job.channels,
				Offset:      job.offset,
				Duration:    job.mf.Duration,
			})
			if err != nil {
				release()
				log.Error(ctx, "Error starting transcoder", "id", job.mf.ID, err)
				return nil, os.ErrInvalid
			}
			if spatialProduced != nil {
				out = &countingReadCloser{ReadCloser: out, counter: spatialProduced}
			}
			return &releasingReadCloser{ReadCloser: out, release: release}, nil
		})
}

// userName extracts the username from the context for logging purposes.
func userName(ctx context.Context) string {
	if user, ok := request.UserFrom(ctx); !ok {
		return "UNKNOWN"
	} else {
		return user.UserName
	}
}

// limiterKey returns the per-user bucket key used by the transcode limiter.
// For anonymous requests (e.g. public shares) it returns the empty string,
// which signals the limiter to skip the per-user cap entirely — otherwise
// every anonymous viewer of a public share would collide on the same key
// and starve each other within MaxConcurrentPerUser slots. The global cap
// still applies and remains the protection against runaway anonymous load.
func limiterKey(ctx context.Context) string {
	if user, ok := request.UserFrom(ctx); ok {
		return user.UserName
	}
	return ""
}
