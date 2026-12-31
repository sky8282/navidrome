package stream

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/core/ffmpeg"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model/request"
)

const (
	spatialCacheMetaMagic  = "NDSC"
	spatialCacheMetaVer    = uint32(1)
	spatialCacheMetaHeader = 41
	spatialMetaFlushStep   = 8
)

type spatialSegCache struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	entries  map[string]*spatialSegEntry
}

type spatialSegEntry struct {
	cache      *spatialSegCache
	key        string
	dataPath   string
	metaPath   string
	headerSize int64
	stride     int64
	segCount   int
	total      int64

	mu           sync.Mutex
	cond         *sync.Cond
	file         *os.File
	headerDone   bool
	done         []byte
	doneCount    int
	readers      int
	latestReqSeq uint64
	lastAccess   time.Time

	prodActive  bool
	prodGen     uint64
	prodUser    string
	prodStarted time.Time
	prodCurSeg  int
	prodCancel  context.CancelFunc
	prodDone    chan struct{}
	prodErr     error
	prodErrGen  uint64
	idleTimer   *time.Timer
}

type spatialDiskEntry struct {
	base    string
	modTime time.Time
	size    int64
}

func newSpatialSegCache() *spatialSegCache {
	base, err := conf.Server().CacheFolder.Path()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, consts.TranscodingCacheDir, "spatial")
	_ = os.MkdirAll(dir, 0o750)
	return &spatialSegCache{
		dir:      dir,
		maxBytes: parseCacheSizeBytes(conf.Server().TranscodingCacheSize),
		entries:  make(map[string]*spatialSegEntry),
	}
}

func parseCacheSizeBytes(raw string) int64 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" || s == "0" {
		return 512 * 1024 * 1024
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "TIB"):
		mult = 1 << 40
		s = strings.TrimSuffix(s, "TIB")
	case strings.HasSuffix(s, "TB"):
		mult = 1 << 40
		s = strings.TrimSuffix(s, "TB")
	case strings.HasSuffix(s, "T"):
		mult = 1 << 40
		s = strings.TrimSuffix(s, "T")
	case strings.HasSuffix(s, "GIB"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "GIB")
	case strings.HasSuffix(s, "GB"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "GB")
	case strings.HasSuffix(s, "G"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "MIB"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "MIB")
	case strings.HasSuffix(s, "MB"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "M"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "KIB"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "KIB")
	case strings.HasSuffix(s, "KB"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "KB")
	case strings.HasSuffix(s, "K"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "B"):
		s = strings.TrimSuffix(s, "B")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v <= 0 {
		return 512 * 1024 * 1024
	}
	return int64(v * float64(mult))
}

func spatialCacheBaseName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

func (c *spatialSegCache) getOrCreate(key string, headerSize, stride int64, segCount int, total int64) (*spatialSegEntry, error) {
	c.mu.Lock()
	if existing, ok := c.entries[key]; ok {
		existing.mu.Lock()
		same := existing.headerSize == headerSize && existing.stride == stride && existing.segCount == segCount && existing.total == total
		if same {
			existing.lastAccess = time.Now()
			existing.mu.Unlock()
			c.mu.Unlock()
			return existing, nil
		}
		if existing.idleTimer != nil {
			existing.idleTimer.Stop()
			existing.idleTimer = nil
		}
		oldCancel := existing.prodCancel
		existing.prodCancel = nil
		existing.prodActive = false
		if existing.file != nil {
			_ = existing.file.Close()
			existing.file = nil
		}
		existing.mu.Unlock()
		delete(c.entries, key)
		if oldCancel != nil {
			oldCancel()
		}
	}

	base := spatialCacheBaseName(key)
	e := &spatialSegEntry{
		cache:      c,
		key:        key,
		dataPath:   filepath.Join(c.dir, base+".m4a"),
		metaPath:   filepath.Join(c.dir, base+".meta"),
		headerSize: headerSize,
		stride:     stride,
		segCount:   segCount,
		total:      total,
		done:       make([]byte, (segCount+7)/8),
		lastAccess: time.Now(),
	}
	e.cond = sync.NewCond(&e.mu)

	if !e.loadFromDiskLocked() {
		if err := os.MkdirAll(c.dir, 0o750); err != nil {
			c.mu.Unlock()
			return nil, err
		}
		f, err := os.OpenFile(e.dataPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			c.mu.Unlock()
			return nil, err
		}
		if err := f.Truncate(total); err != nil {
			_ = f.Close()
			c.mu.Unlock()
			return nil, err
		}
		_ = f.Close()
		_ = e.saveMetaLocked()
	} else {
		now := time.Now()
		_ = os.Chtimes(e.dataPath, now, now)
	}

	c.entries[key] = e
	c.mu.Unlock()

	go c.evictIfNeeded(key)
	return e, nil
}

func (c *spatialSegCache) cancelOthers(user, currentKey string) {
	if user == "" {
		return
	}
	type activeEntry struct {
		entry   *spatialSegEntry
		started time.Time
	}
	var toCancel []context.CancelFunc
	var activeOthers []activeEntry

	c.mu.Lock()
	for k, e := range c.entries {
		if k == currentKey {
			continue
		}
		e.mu.Lock()
		if !e.prodActive || e.prodCancel == nil {
			e.mu.Unlock()
			continue
		}
		if e.readers == 0 {
			if e.idleTimer != nil {
				e.idleTimer.Stop()
				e.idleTimer = nil
			}
			toCancel = append(toCancel, e.prodCancel)
		} else if e.prodUser == user {
			activeOthers = append(activeOthers, activeEntry{entry: e, started: e.prodStarted})
		}
		e.mu.Unlock()
	}
	for len(activeOthers) >= 2 {
		oldestIdx := 0
		for i := 1; i < len(activeOthers); i++ {
			if activeOthers[i].started.Before(activeOthers[oldestIdx].started) {
				oldestIdx = i
			}
		}
		old := activeOthers[oldestIdx].entry
		activeOthers = append(activeOthers[:oldestIdx], activeOthers[oldestIdx+1:]...)
		old.mu.Lock()
		if old.idleTimer != nil {
			old.idleTimer.Stop()
			old.idleTimer = nil
		}
		if old.prodActive && old.prodCancel != nil {
			toCancel = append(toCancel, old.prodCancel)
		}
		old.mu.Unlock()
	}
	c.mu.Unlock()

	for _, cancel := range toCancel {
		cancel()
	}
}

func (c *spatialSegCache) evictIfNeeded(keepKey string) {
	if c.maxBytes <= 0 {
		return
	}
	protected := make(map[string]struct{})
	baseToKey := make(map[string]string)

	c.mu.Lock()
	for k, e := range c.entries {
		base := spatialCacheBaseName(k)
		baseToKey[base] = k
		e.mu.Lock()
		busy := k == keepKey || e.readers > 0 || e.prodActive
		e.mu.Unlock()
		if busy {
			protected[base] = struct{}{}
		}
	}
	c.mu.Unlock()
	if keepKey != "" {
		protected[spatialCacheBaseName(keepKey)] = struct{}{}
	}

	dirEntries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	var totalSize int64
	var candidates []spatialDiskEntry
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".m4a") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		sz := info.Size()
		totalSize += sz
		base := strings.TrimSuffix(de.Name(), ".m4a")
		if _, skip := protected[base]; skip {
			continue
		}
		candidates = append(candidates, spatialDiskEntry{
			base:    base,
			modTime: info.ModTime(),
			size:    sz,
		})
	}
	if totalSize <= c.maxBytes {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.Before(candidates[j].modTime)
	})
	for _, cand := range candidates {
		if totalSize <= c.maxBytes {
			break
		}
		canDelete := true
		c.mu.Lock()
		if k, ok := baseToKey[cand.base]; ok {
			if e, exists := c.entries[k]; exists {
				e.mu.Lock()
				if e.readers > 0 || e.prodActive {
					canDelete = false
				} else {
					if e.file != nil {
						_ = e.file.Close()
						e.file = nil
					}
					delete(c.entries, k)
				}
				e.mu.Unlock()
			}
		}
		c.mu.Unlock()
		if !canDelete {
			continue
		}
		_ = os.Remove(filepath.Join(c.dir, cand.base+".m4a"))
		_ = os.Remove(filepath.Join(c.dir, cand.base+".meta"))
		_ = os.Remove(filepath.Join(c.dir, cand.base+".meta.tmp"))
		totalSize -= cand.size
	}
}

func (e *spatialSegEntry) hasSegLocked(idx int) bool {
	if idx < 0 || idx >= e.segCount {
		return false
	}
	return (e.done[idx>>3] & (1 << uint(idx&7))) != 0
}

func (e *spatialSegEntry) markSegLocked(idx int) {
	if idx < 0 || idx >= e.segCount {
		return
	}
	mask := byte(1 << uint(idx&7))
	if (e.done[idx>>3] & mask) == 0 {
		e.done[idx>>3] |= mask
		e.doneCount++
	}
}

func (e *spatialSegEntry) isCompleteLocked() bool {
	return e.headerDone && e.doneCount >= e.segCount
}

func (e *spatialSegEntry) IsComplete() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isCompleteLocked()
}

func (e *spatialSegEntry) HasRange(start, end int64) bool {
	if start < 0 || end < start || end >= e.total {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if start < e.headerSize {
		if !e.headerDone {
			return false
		}
		if end < e.headerSize {
			return true
		}
		start = e.headerSize
	}
	firstSeg := int((start - e.headerSize) / e.stride)
	lastSeg := int((end - e.headerSize) / e.stride)
	if lastSeg >= e.segCount {
		lastSeg = e.segCount - 1
	}
	for s := firstSeg; s <= lastSeg; s++ {
		if !e.hasSegLocked(s) {
			return false
		}
	}
	return true
}

func (e *spatialSegEntry) openCompleteFile() (*os.File, bool) {
	e.mu.Lock()
	complete := e.isCompleteLocked()
	e.mu.Unlock()
	if !complete {
		return nil, false
	}
	f, err := os.Open(e.dataPath)
	if err != nil {
		return nil, false
	}
	info, err := f.Stat()
	if err != nil || info.Size() != e.total {
		_ = f.Close()
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(e.dataPath, now, now)
	return f, true
}

func (e *spatialSegEntry) loadFromDiskLocked() bool {
	data, err := os.ReadFile(e.metaPath)
	if err != nil || len(data) != spatialCacheMetaHeader+len(e.done) {
		return false
	}
	if string(data[0:4]) != spatialCacheMetaMagic || binary.BigEndian.Uint32(data[4:8]) != spatialCacheMetaVer {
		return false
	}
	if int64(binary.BigEndian.Uint64(data[8:16])) != e.headerSize ||
		int64(binary.BigEndian.Uint64(data[16:24])) != e.stride ||
		int(binary.BigEndian.Uint64(data[24:32])) != e.segCount ||
		int64(binary.BigEndian.Uint64(data[32:40])) != e.total {
		return false
	}
	info, err := os.Stat(e.dataPath)
	if err != nil || info.Size() != e.total {
		return false
	}
	e.headerDone = data[40] == 1
	copy(e.done, data[41:])
	count := 0
	for i := 0; i < e.segCount; i++ {
		if e.hasSegLocked(i) {
			count++
		}
	}
	e.doneCount = count
	return true
}

func (e *spatialSegEntry) saveMetaLocked() error {
	buf := make([]byte, spatialCacheMetaHeader+len(e.done))
	copy(buf[0:4], spatialCacheMetaMagic)
	binary.BigEndian.PutUint32(buf[4:8], spatialCacheMetaVer)
	binary.BigEndian.PutUint64(buf[8:16], uint64(e.headerSize))
	binary.BigEndian.PutUint64(buf[16:24], uint64(e.stride))
	binary.BigEndian.PutUint64(buf[24:32], uint64(e.segCount))
	binary.BigEndian.PutUint64(buf[32:40], uint64(e.total))
	if e.headerDone {
		buf[40] = 1
	}
	copy(buf[41:], e.done)
	tmpPath := e.metaPath + ".tmp"
	if err := os.WriteFile(tmpPath, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, e.metaPath)
}

func (e *spatialSegEntry) openFileLocked() (bool, error) {
	if e.file != nil {
		return false, nil
	}
	f, err := os.OpenFile(e.dataPath, os.O_RDWR, 0o600)
	if err == nil {
		if info, sErr := f.Stat(); sErr == nil && info.Size() == e.total {
			e.file = f
			return false, nil
		}
		_ = f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	e.headerDone = false
	clear(e.done)
	e.doneCount = 0
	if err := os.MkdirAll(filepath.Dir(e.dataPath), 0o750); err != nil {
		return false, err
	}
	f, err = os.OpenFile(e.dataPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	if err := f.Truncate(e.total); err != nil {
		_ = f.Close()
		return false, err
	}
	e.file = f
	return true, nil
}

func (e *spatialSegEntry) maybeCloseFileLocked() {
	if e.readers == 0 && !e.prodActive && e.file != nil {
		_ = e.file.Close()
		e.file = nil
	}
}

func (e *spatialSegEntry) acquireReader() uint64 {
	e.mu.Lock()
	e.readers++
	e.lastAccess = time.Now()
	e.latestReqSeq++
	reqSeq := e.latestReqSeq
	if e.idleTimer != nil {
		e.idleTimer.Stop()
		e.idleTimer = nil
	}
	e.mu.Unlock()
	return reqSeq
}

func (e *spatialSegEntry) releaseReader() {
	e.mu.Lock()
	if e.readers > 0 {
		e.readers--
	}
	if e.readers == 0 {
		if e.prodActive && e.prodCancel != nil {
			gen := e.prodGen
			if e.idleTimer != nil {
				e.idleTimer.Stop()
			}
			e.idleTimer = time.AfterFunc(spatialIdleCancelGrace, func() {
				e.cancelProducerIfIdle(gen)
			})
		} else {
			e.maybeCloseFileLocked()
		}
	}
	e.mu.Unlock()
}

func (e *spatialSegEntry) cancelProducerIfIdle(gen uint64) {
	var cancel context.CancelFunc
	e.mu.Lock()
	if e.readers == 0 && e.prodActive && e.prodGen == gen {
		cancel = e.prodCancel
		e.idleTimer = nil
	}
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *spatialSegEntry) startProducerLocked(ctx context.Context, user string, job *streamJob, startSeg int) error {
	if _, err := e.openFileLocked(); err != nil {
		return err
	}
	oldCancel := e.prodCancel
	prevDone := e.prodDone
	if e.idleTimer != nil {
		e.idleTimer.Stop()
		e.idleTimer = nil
	}

	e.prodGen++
	gen := e.prodGen
	prodCtx, cancel := context.WithTimeout(request.AddValues(context.Background(), ctx), 5*time.Minute)
	doneCh := make(chan struct{})

	e.prodActive = true
	e.prodUser = user
	e.prodStarted = time.Now()
	e.prodCurSeg = startSeg
	e.prodCancel = cancel
	e.prodDone = doneCh
	e.prodErr = nil
	f := e.file

	if oldCancel != nil {
		oldCancel()
	}

	log.Debug(ctx, "Starting spatial segment producer", "id", job.mf.ID, "startSeg", startSeg, "headerDone", e.headerDone, "doneCount", e.doneCount, "segCount", e.segCount)
	go e.runProducer(prodCtx, cancel, gen, job, startSeg, f, prevDone, doneCh)
	return nil
}

func padSegmentFree(segBuf []byte, n int) {
	rem := len(segBuf) - n
	if rem <= 0 {
		return
	}
	clear(segBuf[n:])
	if rem >= 8 {
		binary.BigEndian.PutUint32(segBuf[n:n+4], uint32(rem))
		copy(segBuf[n+4:n+8], "free")
	}
}

func (e *spatialSegEntry) fillRemainingFree(f *os.File, fromSeg int) {
	freeSeg := make([]byte, e.stride)
	padSegmentFree(freeSeg, 0)
	for s := fromSeg; s < e.segCount; s++ {
		e.mu.Lock()
		already := e.hasSegLocked(s)
		e.mu.Unlock()
		if already {
			continue
		}
		off := e.headerSize + int64(s)*e.stride
		if _, err := f.WriteAt(freeSeg, off); err != nil {
			return
		}
		e.mu.Lock()
		e.markSegLocked(s)
		e.cond.Broadcast()
		e.mu.Unlock()
	}
}

func (e *spatialSegEntry) runProducer(ctx context.Context, cancel context.CancelFunc, gen uint64, job *streamJob, startSeg int, f *os.File, prevDone <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer cancel()

	var runErr error
	defer func() {
		e.mu.Lock()
		if e.prodGen == gen {
			e.prodActive = false
			e.prodCancel = nil
			e.prodDone = nil
			if runErr != nil && ctx.Err() == nil {
				e.prodErr = runErr
				e.prodErrGen = gen
			}
			_ = e.saveMetaLocked()
			if e.isCompleteLocked() {
				log.Debug(ctx, "Spatial segment cache completed", "id", job.mf.ID, "segCount", e.segCount, "total", e.total)
			}
			e.maybeCloseFileLocked()
			e.cond.Broadcast()
		} else {
			_ = e.saveMetaLocked()
			e.maybeCloseFileLocked()
		}
		e.mu.Unlock()
	}()

	if prevDone != nil {
		select {
		case <-prevDone:
		case <-ctx.Done():
			return
		}
	}
	if ctx.Err() != nil {
		return
	}

	e.mu.Lock()
	if e.prodGen != gen {
		e.mu.Unlock()
		return
	}
	if startSeg < 0 && e.headerDone {
		startSeg = 0
		e.prodCurSeg = 0
	}
	if startSeg >= 0 {
		for startSeg < e.segCount && e.hasSegLocked(startSeg) {
			startSeg++
		}
		e.prodCurSeg = startSeg
		if startSeg >= e.segCount {
			e.mu.Unlock()
			return
		}
	}
	e.mu.Unlock()

	command := LookupTranscodeCommand(ctx, job.ms.ds, job.format)
	if command == "" {
		runErr = os.ErrInvalid
		return
	}
	release, err := job.ms.limiter.Acquire(ctx, limiterKey(ctx))
	if err != nil {
		runErr = err
		return
	}
	defer release()

	opts := ffmpeg.TranscodeOptions{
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
	}
	if startSeg >= 0 {
		opts.SpatialSkipHead = true
		opts.SpatialStartSec = float64(max(job.offset, 0)) + float64(startSeg)*49152.0/48000.0
		opts.SpatialSeqOffset = uint32(startSeg)
	}

	out, err := job.ms.transcoder.Transcode(ctx, opts)
	if err != nil {
		runErr = err
		return
	}
	defer func() { _ = out.Close() }()

	curSeg := startSeg
	if curSeg < 0 {
		hdr := make([]byte, e.headerSize)
		if _, err := io.ReadFull(out, hdr); err != nil {
			runErr = err
			return
		}
		if _, err := f.WriteAt(hdr, 0); err != nil {
			runErr = err
			return
		}
		e.mu.Lock()
		e.headerDone = true
		e.prodCurSeg = 0
		_ = e.saveMetaLocked()
		e.cond.Broadcast()
		e.mu.Unlock()
		curSeg = 0
	}

	segBuf := make([]byte, e.stride)
	sinceFlush := 0
	producedSegs := 0
	for curSeg < e.segCount {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		if e.prodGen != gen {
			e.mu.Unlock()
			return
		}
		if e.hasSegLocked(curSeg) {
			doneCount := e.doneCount
			e.mu.Unlock()
			log.Debug(ctx, "Stopping spatial segment producer at cached segment", "id", job.mf.ID, "stopSeg", curSeg, "doneCount", doneCount, "segCount", e.segCount)
			return
		}
		e.prodCurSeg = curSeg
		e.mu.Unlock()

		n, rErr := io.ReadFull(out, segBuf)
		if rErr != nil {
			if ctx.Err() != nil {
				return
			}
			if rErr == io.EOF || rErr == io.ErrUnexpectedEOF {
				if n == 0 && producedSegs == 0 && curSeg < e.segCount-4 {
					runErr = io.ErrUnexpectedEOF
					return
				}
				if n > 0 {
					padSegmentFree(segBuf, n)
					off := e.headerSize + int64(curSeg)*e.stride
					if _, wErr := f.WriteAt(segBuf, off); wErr != nil {
						runErr = wErr
						return
					}
					e.mu.Lock()
					e.markSegLocked(curSeg)
					curSeg++
					e.prodCurSeg = curSeg
					e.cond.Broadcast()
					e.mu.Unlock()
				}
				e.fillRemainingFree(f, curSeg)
				return
			}
			runErr = rErr
			return
		}

		off := e.headerSize + int64(curSeg)*e.stride
		if _, wErr := f.WriteAt(segBuf, off); wErr != nil {
			runErr = wErr
			return
		}
		producedSegs++
		sinceFlush++
		e.mu.Lock()
		e.markSegLocked(curSeg)
		curSeg++
		e.prodCurSeg = curSeg
		if sinceFlush >= spatialMetaFlushStep || e.isCompleteLocked() {
			sinceFlush = 0
			_ = e.saveMetaLocked()
		}
		e.cond.Broadcast()
		e.mu.Unlock()
	}
}

func (e *spatialSegEntry) readAt(ctx context.Context, reqSeq uint64, user string, job *streamJob, pos, maxEnd int64, dst []byte) (int, error) {
	if pos >= e.total || pos > maxEnd || len(dst) == 0 {
		return 0, io.EOF
	}
	stop := context.AfterFunc(ctx, func() {
		e.mu.Lock()
		e.cond.Broadcast()
		e.mu.Unlock()
	})
	defer stop()

	e.mu.Lock()
	lastErrGen := e.prodErrGen
	for {
		if err := ctx.Err(); err != nil {
			e.mu.Unlock()
			return 0, err
		}

		if pos < e.headerSize {
			if e.headerDone {
				recreated, err := e.openFileLocked()
				if err != nil {
					e.mu.Unlock()
					return 0, err
				}
				if recreated {
					_ = e.saveMetaLocked()
					continue
				}
				availEnd := e.headerSize
				for s := 0; s < e.segCount && availEnd < maxEnd+1 && availEnd-pos < int64(len(dst)); s++ {
					if !e.hasSegLocked(s) {
						break
					}
					availEnd += e.stride
				}
				f := e.file
				e.mu.Unlock()
				toRead := min(int64(len(dst)), min(maxEnd+1, availEnd)-pos)
				return f.ReadAt(dst[:toRead], pos)
			}

			waitExisting := e.prodActive && (e.prodCurSeg < 0 || reqSeq < e.latestReqSeq)
			if !waitExisting {
				if e.prodErr != nil && e.prodErrGen != lastErrGen {
					err := e.prodErr
					e.mu.Unlock()
					return 0, err
				}
				if err := e.startProducerLocked(ctx, user, job, -1); err != nil {
					e.mu.Unlock()
					return 0, err
				}
			}
			e.cond.Wait()
			continue
		}

		segIdx := int((pos - e.headerSize) / e.stride)
		if segIdx >= e.segCount {
			e.mu.Unlock()
			return 0, io.EOF
		}
		if e.hasSegLocked(segIdx) {
			recreated, err := e.openFileLocked()
			if err != nil {
				e.mu.Unlock()
				return 0, err
			}
			if recreated {
				_ = e.saveMetaLocked()
				continue
			}
			availEnd := e.headerSize + int64(segIdx+1)*e.stride
			for s := segIdx + 1; s < e.segCount && availEnd < maxEnd+1 && availEnd-pos < int64(len(dst)); s++ {
				if !e.hasSegLocked(s) {
					break
				}
				availEnd += e.stride
			}
			f := e.file
			e.mu.Unlock()
			toRead := min(int64(len(dst)), min(maxEnd+1, availEnd)-pos)
			return f.ReadAt(dst[:toRead], pos)
		}

		waitExisting := false
		if e.prodActive {
			if e.prodCurSeg < 0 && segIdx < spatialDirectSeekMinSegs {
				waitExisting = true
			} else if e.prodCurSeg >= 0 && segIdx >= e.prodCurSeg && segIdx-e.prodCurSeg <= spatialDirectSeekMinSegs {
				waitExisting = true
			} else if reqSeq < e.latestReqSeq {
				waitExisting = true
			}
		}
		if !waitExisting {
			if e.prodErr != nil && e.prodErrGen != lastErrGen {
				err := e.prodErr
				e.mu.Unlock()
				return 0, err
			}
			targetStart := segIdx
			if segIdx == 0 && !e.headerDone {
				targetStart = -1
			}
			if err := e.startProducerLocked(ctx, user, job, targetStart); err != nil {
				e.mu.Unlock()
				return 0, err
			}
		}
		e.cond.Wait()
	}
}
