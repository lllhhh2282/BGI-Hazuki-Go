// Package pipeline implements the full BGI ARC unpacking and conversion pipeline.
package pipeline

import (
	"encoding/binary"
	"fmt"
	"image/png"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lllhhh2282/BGI-Hazuki-Go/internal/bse"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/arc"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/asset"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/audio"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/cbg"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/dsc"
)

// PngCompressionMode selects the PNG compression speed/size trade-off during
// unpacking. All modes produce standard lossless PNG files.
type PngCompressionMode int

const (
	// PngFast (default) uses png.BestSpeed for faster unpacking while keeping
	// lossless compression.
	PngFast PngCompressionMode = iota
	// PngDefault uses Go's png.DefaultCompression (smaller files, slower).
	PngDefault
	// PngNone uses png.NoCompression (fastest CPU, largest files).
	PngNone
)

func (m PngCompressionMode) pngLevel() png.CompressionLevel {
	switch m {
	case PngDefault:
		return png.DefaultCompression
	case PngNone:
		return png.NoCompression
	default:
		return png.BestSpeed
	}
}

// Options configures the unpacking pipeline.
type Options struct {
	UnpackRoot     string
	DecodeCodepage uint32
	EncodeCodepage uint32
	// Workers sets the concurrency level for unpacking & asset conversion.
	// If <= 0, runtime.NumCPU() is used.
	Workers int
	// PngCompression selects the PNG compression speed/size trade-off.
	// Zero value defaults to PngFast.
	PngCompression PngCompressionMode
}

// Result reports the outcome of a pipeline run.
type Result struct {
	UnpackRoot     string
	ArchiveCount   int
	ExtractedCount int
	ProcessedCount int
	ConvertedCount int
	SkippedCount   int
}

// Progress describes the current pipeline progress.
type Progress struct {
	Completed   int
	Total       int
	CurrentItem string
}

// Callbacks receives pipeline events. All callbacks are invoked serially by
// the pipeline, so implementations do not need to be goroutine-safe.
type Callbacks struct {
	OnLog      func(line string)
	OnProgress func(p Progress)
}

const (
	// Entries at or above this size are probed by their 80-byte prefix first;
	// Unknown and BgiAudio entries are streamed directly to disk without
	// allocating a full entry buffer or blocking other workers' memory budget.
	streamThreshold = 4 * 1024 * 1024
	streamCopyBufSz = 1024 * 1024
	maxOpenArchives = 16
)

var streamBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, streamCopyBufSz)
		return &b
	},
}

type managedArchive struct {
	archive   *arc.Archive
	remaining atomic.Int64
	sem       chan struct{}
}

func (m *managedArchive) release() {
	if m.remaining.Add(-1) == 0 {
		_ = m.archive.Close()
		<-m.sem
	}
}

type unpackJob struct {
	ma      *managedArchive
	entry   arc.Entry
	outPath string
}

type byteLimiter struct {
	mu       sync.Mutex
	cond     *sync.Cond
	limit    int64
	inFlight int64
}

func newByteLimiter(limit int64) *byteLimiter {
	l := &byteLimiter{limit: limit}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *byteLimiter) Acquire(n int64) {
	if n <= 0 {
		return
	}
	l.mu.Lock()
	for l.inFlight > 0 && l.inFlight+n > l.limit {
		l.cond.Wait()
	}
	l.inFlight += n
	l.mu.Unlock()
}

func (l *byteLimiter) Release(n int64) {
	if n <= 0 {
		return
	}
	l.mu.Lock()
	l.inFlight -= n
	l.cond.Broadcast()
	l.mu.Unlock()
}

type pipelineState struct {
	mu            sync.Mutex
	result        Result
	progressValue int
	totalWork     int
	cb            Callbacks
	firstErr      error
}

func (s *pipelineState) logf(format string, args ...any) {
	if s.cb.OnLog == nil {
		return
	}
	line := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.cb.OnLog(line)
	s.mu.Unlock()
}

func (s *pipelineState) progress(completed, total int, item string) {
	if s.cb.OnProgress == nil {
		return
	}
	s.mu.Lock()
	s.cb.OnProgress(Progress{
		Completed:   completed,
		Total:       total,
		CurrentItem: item,
	})
	s.mu.Unlock()
}

func (s *pipelineState) markExtracted(relPath string) {
	s.mu.Lock()
	s.result.ExtractedCount++
	s.progressValue++
	if s.cb.OnProgress != nil {
		s.cb.OnProgress(Progress{
			Completed:   s.progressValue,
			Total:       s.totalWork,
			CurrentItem: "解包 " + relPath,
		})
	}
	s.mu.Unlock()
}

func (s *pipelineState) markProcessed(converted, skipped bool, currentItem string) {
	s.mu.Lock()
	s.result.ProcessedCount++
	if converted {
		s.result.ConvertedCount++
	}
	if skipped {
		s.result.SkippedCount++
	}
	s.progressValue++
	if s.cb.OnProgress != nil {
		s.cb.OnProgress(Progress{
			Completed:   s.progressValue,
			Total:       s.totalWork,
			CurrentItem: currentItem,
		})
	}
	s.mu.Unlock()
}

func (s *pipelineState) setError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.firstErr == nil {
		s.firstErr = err
	}
	s.mu.Unlock()
}

func (s *pipelineState) err() error {
	s.mu.Lock()
	err := s.firstErr
	s.mu.Unlock()
	return err
}

// RunFullUnpackPipeline collects ARC archives from inputs, streams entries
// across multiple archives concurrently, and converts supported assets directly
// without unnecessary temporary disk round-trips.
func RunFullUnpackPipeline(inputs []string, opts Options, cb Callbacks) (Result, error) {
	if len(inputs) == 0 {
		return Result{}, fmt.Errorf("pipeline: no inputs provided")
	}

	arcFiles, err := collectArcFiles(inputs)
	if err != nil {
		return Result{}, err
	}
	if len(arcFiles) == 0 {
		return Result{}, fmt.Errorf("pipeline: no valid .arc files were provided")
	}

	root := opts.UnpackRoot
	if root == "" {
		root = filepath.Join(".", "unpack")
	}
	root = filepath.Clean(root)

	state := &pipelineState{cb: cb}
	state.logf("[ROOT] 输出目录: %s", root)
	state.logf("[SCAN] 发现可处理 ARC 文件: %d", len(arcFiles))

	if err := os.MkdirAll(root, 0o755); err != nil {
		return Result{}, fmt.Errorf("pipeline: failed to create root directory: %w", err)
	}

	type archivePlan struct {
		info      *arc.ArchiveInfo
		outDir    string
		totalSize int64
	}

	plans := make([]archivePlan, 0, len(arcFiles))
	usedNames := make(map[string]struct{}, len(arcFiles))
	totalEntries := 0

	for _, arcPath := range arcFiles {
		info, err := arc.ReadArcArchiveInfo(arcPath)
		if err != nil {
			return Result{}, fmt.Errorf("pipeline: failed to read %s: %w", arcPath, err)
		}
		var sz int64
		for _, e := range info.Entries {
			sz += int64(e.Size)
		}
		totalEntries += len(info.Entries)
		state.logf("[ARC] %s : %d 个文件", arcPath, len(info.Entries))
		plans = append(plans, archivePlan{
			info:      info,
			outDir:    makeUniqueOutputDir(root, info.ArcPath, usedNames),
			totalSize: sz,
		})
	}

	// Schedule largest archives first (LPT) so large videos and big CG archives
	// start immediately and overlap with smaller archives without tail stalls.
	sort.SliceStable(plans, func(i, j int) bool {
		return plans[i].totalSize > plans[j].totalSize
	})

	state.totalWork = totalEntries * 2
	state.result = Result{
		UnpackRoot:   root,
		ArchiveCount: len(plans),
	}
	state.progress(0, state.totalWork, "等待开始")

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if workers < 1 {
		workers = 1
	}
	if totalEntries > 0 && workers > totalEntries {
		workers = totalEntries
	}

	// Keep in-flight memory bounded for in-memory decoded assets.
	memBudget := int64(256 * 1024 * 1024)
	if bits.UintSize == 32 {
		memBudget = 64 * 1024 * 1024
	}
	limiter := newByteLimiter(memBudget)
	pngLevel := opts.PngCompression.pngLevel()

	jobs := make(chan unpackJob, workers*4)
	var poolWg sync.WaitGroup
	poolWg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer poolWg.Done()
			const maxRetainBuf = 4 * 1024 * 1024
			var rawBuf []byte
			for job := range jobs {
				if state.err() == nil {
					rawBuf = runUnpackJob(job, rawBuf, maxRetainBuf, opts, pngLevel, limiter, state)
				}
				job.ma.release()
			}
		}()
	}

	// Allow up to maxOpenArchives open simultaneously so archives overlap
	// without per-archive drain barriers, while keeping FD usage bounded.
	openSem := make(chan struct{}, maxOpenArchives)
	var runErr error

	for _, plan := range plans {
		if err := state.err(); err != nil {
			runErr = err
			break
		}

		if _, err := os.Stat(plan.outDir); err == nil {
			_ = os.RemoveAll(plan.outDir)
		}
		if err := os.MkdirAll(plan.outDir, 0o755); err != nil {
			runErr = fmt.Errorf("pipeline: failed to create output directory: %w", err)
			break
		}
		state.logf("[UNPACK] %s -> %s", plan.info.ArcPath, plan.outDir)

		entries := plan.info.Entries
		if len(entries) == 0 {
			continue
		}

		// Pre-create all unique output directories once.
		createdDirs := map[string]struct{}{filepath.Clean(plan.outDir): {}}
		entryPaths := make([]string, len(entries))
		for i, e := range entries {
			outPath := filepath.Join(plan.outDir, e.RelativePath)
			entryPaths[i] = outPath
			parent := filepath.Dir(outPath)
			if _, ok := createdDirs[parent]; !ok {
				if err := os.MkdirAll(parent, 0o755); err != nil {
					runErr = fmt.Errorf("pipeline: failed to create output directory %s: %w", parent, err)
					break
				}
				createdDirs[parent] = struct{}{}
			}
		}
		if runErr != nil {
			break
		}

		// Sort entry indices by descending size (LPT) so huge streaming files
		// and largest CGs start first instead of creating tail latency.
		order := make([]int, len(entries))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool {
			return entries[order[i]].Size > entries[order[j]].Size
		})

		openSem <- struct{}{}
		archive, err := arc.OpenArchive(plan.info.ArcPath)
		if err != nil {
			<-openSem
			runErr = fmt.Errorf("pipeline: failed to open %s: %w", plan.info.ArcPath, err)
			break
		}

		ma := &managedArchive{
			archive: archive,
			sem:     openSem,
		}
		ma.remaining.Store(int64(len(entries)))

		for _, idx := range order {
			jobs <- unpackJob{
				ma:      ma,
				entry:   entries[idx],
				outPath: entryPaths[idx],
			}
		}
	}

	close(jobs)
	poolWg.Wait()

	if runErr == nil {
		runErr = state.err()
	}
	if runErr != nil {
		return state.result, runErr
	}

	state.logf("[DONE] ARC=%d, extracted=%d, processed=%d, converted=%d, skipped=%d",
		state.result.ArchiveCount, state.result.ExtractedCount, state.result.ProcessedCount,
		state.result.ConvertedCount, state.result.SkippedCount)
	state.progress(state.totalWork, state.totalWork, "完成")

	return state.result, nil
}

func runUnpackJob(job unpackJob, rawBuf []byte, maxRetainBuf int, opts Options,
	pngLevel png.CompressionLevel, limiter *byteLimiter, state *pipelineState) []byte {
	entrySize := int64(job.entry.Size)

	// Fast streaming path for large entries (>= 4MB) that don't require full-buffer
	// decompression (e.g. .mpg videos, large raw blobs, large BGI audio tracks).
	if entrySize >= streamThreshold {
		handled, fatalErr := tryStreamLargeEntry(job.ma.archive, job.entry, job.outPath, state)
		if fatalErr != nil {
			state.setError(fatalErr)
			return rawBuf
		}
		if handled {
			return rawBuf
		}
	}

	limiter.Acquire(entrySize)
	defer limiter.Release(entrySize)

	var readBuf []byte
	var err error
	if int(job.entry.Size) <= maxRetainBuf {
		rawBuf, err = job.ma.archive.ReadEntryInto(job.entry, rawBuf)
		readBuf = rawBuf
	} else {
		readBuf, err = job.ma.archive.ReadEntryBytes(job.entry)
	}
	if err != nil {
		state.setError(fmt.Errorf("pipeline: failed to extract %s: %w", job.entry.RelativePath, err))
		return rawBuf
	}

	state.markExtracted(job.entry.RelativePath)
	processInMemoryEntry(job.outPath, readBuf, opts, pngLevel, state)
	return rawBuf
}

// tryStreamLargeEntry probes only the first 80 bytes of a large entry. If it is
// an Unknown file or BgiAudio container, it streams directly from the archive to
// disk using a pooled 1MB buffer without allocating the full entry or acquiring
// the in-memory byteLimiter.
func tryStreamLargeEntry(archive *arc.Archive, e arc.Entry, outPath string, state *pipelineState) (handled bool, fatalErr error) {
	var prefix [80]byte
	n, err := archive.ReadEntryPrefix(e, prefix[:])
	if err != nil {
		return false, fmt.Errorf("pipeline: failed to probe %s: %w", e.RelativePath, err)
	}
	head := prefix[:n]

	wasBse := bse.IsBseContainer(head)
	innerHead := head
	innerSize := int64(e.Size)
	if wasBse {
		decrypted, bseErr := bse.DecryptBseInPlace(head)
		if bseErr != nil {
			// Corrupt BSE: stream raw file as fallback and mark skipped.
			state.markExtracted(e.RelativePath)
			_ = streamSectionToFile(archive, e, nil, 0, int64(e.Size), outPath)
			state.logf("[SKIP] %s -> probe error: %v", outPath, bseErr)
			state.markProcessed(false, true, "处理 "+filepath.Base(outPath))
			return true, nil
		}
		innerHead = decrypted // 64 decrypted bytes (entry offsets 16..80)
		innerSize = int64(e.Size) - 16
	}

	info := asset.ProbeAssetBytes(innerHead)
	switch info.Kind {
	case asset.CbgImage, asset.DscScript, asset.RawCompiledScript:
		// Needs full-buffer decoding in memory.
		return false, nil

	case asset.BgiAudio:
		if len(innerHead) < 12 {
			return false, nil
		}
		hdrSize := int64(binary.LittleEndian.Uint32(innerHead[0:4]))
		payloadSize := int64(binary.LittleEndian.Uint32(innerHead[8:12]))
		if hdrSize < 12 || hdrSize+payloadSize > innerSize {
			return false, nil
		}

		state.markExtracted(e.RelativePath)
		oggPath := outPath + ".ogg"
		var streamErr error
		if !wasBse {
			streamErr = streamSectionToFile(archive, e, nil, hdrSize, payloadSize, oggPath)
		} else if hdrSize >= 64 {
			streamErr = streamSectionToFile(archive, e, nil, 16+hdrSize, payloadSize, oggPath)
		} else {
			preEnd := hdrSize + payloadSize
			if preEnd > 64 {
				preEnd = 64
			}
			preSlice := innerHead[hdrSize:preEnd]
			tailLen := payloadSize - int64(len(preSlice))
			streamErr = streamSectionToFile(archive, e, preSlice, 80, tailLen, oggPath)
		}

		if streamErr != nil {
			state.logf("[ERROR] %s -> 音频流式提取失败: %v", outPath, streamErr)
			state.markProcessed(false, true, "处理 "+filepath.Base(outPath))
			return true, nil
		}
		state.logf("[BW->OGG] %s -> %s", outPath, oggPath)
		state.markProcessed(true, false, "处理 "+filepath.Base(outPath))
		return true, nil

	default:
		// Unknown / standard media (e.g. .mpg, .ogg, .wav, .png, etc.): stream directly.
		state.markExtracted(e.RelativePath)
		var streamErr error
		if wasBse {
			streamErr = streamSectionToFile(archive, e, innerHead, 80, int64(e.Size)-80, outPath)
		} else {
			streamErr = streamSectionToFile(archive, e, nil, 0, int64(e.Size), outPath)
		}
		if streamErr != nil {
			state.logf("[ERROR] %s -> 流式原样写入失败: %v", outPath, streamErr)
			state.markProcessed(false, true, "处理 "+filepath.Base(outPath))
			return true, nil
		}
		state.logf("[RAW] %s -> 原样输出 (%d 字节)", outPath, innerSize)
		state.markProcessed(false, false, "处理 "+filepath.Base(outPath))
		return true, nil
	}
}

func streamSectionToFile(archive *arc.Archive, e arc.Entry, prefixBytes []byte, entryOffset, tailLen int64, dstPath string) error {
	f, err := os.Create(dstPath)
	if err != nil {
		return err
	}

	if len(prefixBytes) > 0 {
		if _, err := f.Write(prefixBytes); err != nil {
			_ = f.Close()
			return err
		}
	}

	if tailLen > 0 {
		sr, err := archive.NewEntrySectionReader(e, entryOffset, tailLen)
		if err != nil {
			_ = f.Close()
			return err
		}
		bufPtr := streamBufPool.Get().(*[]byte)
		_, copyErr := io.CopyBuffer(f, sr, *bufPtr)
		streamBufPool.Put(bufPtr)
		if copyErr != nil {
			_ = f.Close()
			return copyErr
		}
	}

	return f.Close()
}

func processInMemoryEntry(path string, raw []byte, opts Options, pngLevel png.CompressionLevel, state *pipelineState) {
	currentItem := "处理 " + filepath.Base(path)
	converted := false
	skipped := false
	defer func() {
		if r := recover(); r != nil {
			skipped = true
			converted = false
			state.logf("[ERROR] %s -> 转换失败: %v", path, r)
		}
		state.markProcessed(converted, skipped, currentItem)
	}()

	data, info, err := asset.DecodeAssetBytesInPlace(raw)
	if err != nil {
		_ = os.WriteFile(path, raw, 0o644)
		state.logf("[SKIP] %s -> probe error: %v", path, err)
		skipped = true
		return
	}

	switch info.Kind {
	case asset.CbgImage:
		state.logf("[CBG] 解析 %s (文件大小: %d 字节)", path, len(data))
		outputPath := path + ".png"
		if err := cbg.DecodeCbgBytesToPng(data, outputPath, pngLevel); err != nil {
			_ = os.WriteFile(path, data, 0o644)
			state.logf("[ERROR] %s -> CBG 转换失败: %v", path, err)
			skipped = true
			return
		}
		state.logf("[CBG->PNG] %s -> %s", path, outputPath)
		converted = true

	case asset.DscScript, asset.RawCompiledScript:
		compiled := data
		containerKind := dsc.RawCompiled
		if info.Kind == asset.DscScript {
			compiled, err = dsc.DecodeDscToCompiled(data)
			if err != nil {
				_ = os.WriteFile(path, data, 0o644)
				state.logf("[ERROR] %s -> DSC 解密失败: %v", path, err)
				skipped = true
				return
			}
			containerKind = dsc.DscCompressed
		}

		if dsc.IsDscImage(compiled) {
			if err := dsc.SaveDscImageAsPngWithCompression(compiled, path, pngLevel); err != nil {
				_ = os.WriteFile(path, data, 0o644)
				state.logf("[ERROR] %s -> DSC 图片保存失败: %v", path, err)
				skipped = true
				return
			}
			state.logf("[DSC->PNG] %s -> %s.png", path, path)
			converted = true
			return
		}

		// Persist the script file so `hazuki text apply` can later patch it.
		if err := os.WriteFile(path, data, 0o644); err != nil {
			state.logf("[ERROR] %s -> 脚本写入失败: %v", path, err)
			skipped = true
			return
		}

		layout, err := dsc.LoadScriptLayoutFromCompiledWithKind(compiled, containerKind)
		if err != nil {
			state.logf("[ERROR] %s -> 脚本布局解析失败: %v", path, err)
			skipped = true
			return
		}
		project, err := dsc.ExtractTextProjectFromLayout(layout, opts.DecodeCodepage, opts.EncodeCodepage)
		if err != nil {
			state.logf("[ERROR] %s -> 文本提取失败: %v", path, err)
			skipped = true
			return
		}
		outputPath := dsc.GetDefaultProjectPath(path)
		if err := dsc.SaveTextProject(project, path, outputPath); err != nil {
			state.logf("[ERROR] %s -> 项目保存失败: %v", path, err)
			skipped = true
			return
		}
		state.logf("[SCRIPT->TXT] %s -> %s", path, outputPath)
		converted = true

	case asset.BgiAudio:
		outputPath := path + ".ogg"
		if err := audio.ExtractBgiAudioBytesToOgg(data, outputPath); err != nil {
			_ = os.WriteFile(path, data, 0o644)
			state.logf("[ERROR] %s -> 音频提取失败: %v", path, err)
			skipped = true
			return
		}
		state.logf("[BW->OGG] %s -> %s", path, outputPath)
		converted = true

	default:
		// Unknown / unsupported: write the (possibly BSE-stripped) bytes as-is.
		if err := os.WriteFile(path, data, 0o644); err != nil {
			state.logf("[ERROR] %s -> 原样写入失败: %v", path, err)
			skipped = true
			return
		}
		state.logf("[RAW] %s -> 原样输出 (%d 字节)", path, len(data))
	}
}

func collectArcFiles(inputs []string) ([]string, error) {
	var out []string
	for _, input := range inputs {
		info, err := os.Stat(input)
		if err != nil {
			continue
		}
		if info.IsDir() {
			err := filepath.WalkDir(input, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if strings.EqualFold(filepath.Ext(path), ".arc") {
					if ok, _ := arc.IsBurikoArcFile(path); ok {
						out = append(out, path)
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			continue
		}
		if strings.EqualFold(filepath.Ext(input), ".arc") {
			if ok, _ := arc.IsBurikoArcFile(input); ok {
				out = append(out, input)
			}
		}
	}

	// Sort and deduplicate by absolute path so the same archive is only processed once.
	absMap := make(map[string]string)
	for _, p := range out {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if _, ok := absMap[abs]; !ok {
			absMap[abs] = p
		}
	}
	unique := make([]string, 0, len(absMap))
	for _, p := range absMap {
		unique = append(unique, p)
	}
	sort.Strings(unique)
	return unique, nil
}

func makeUniqueOutputDir(root, arcPath string, used map[string]struct{}) string {
	base := filepath.Base(arcPath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if base == "" {
		base = "archive"
	}
	candidate := base
	suffix := 2
	for {
		if _, ok := used[candidate]; !ok {
			used[candidate] = struct{}{}
			return filepath.Join(root, candidate)
		}
		candidate = fmt.Sprintf("%s_%d", base, suffix)
		suffix++
	}
}
