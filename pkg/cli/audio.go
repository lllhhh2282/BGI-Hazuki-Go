package cli

import (
	"fmt"
	"os"
	"runtime"
	"sync"

	"github.com/spf13/cobra"

	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/audio"
)

var audioFlags struct {
	jobs int
}

var audioCmd = &cobra.Command{
	Use:   "audio <bw-file>...",
	Short: "从 BGI 音频容器提取 OGG",
	Long:  `将 BGI "bw  " 容器中的裸 OGG 数据提取为 .ogg 文件（目录并发处理）。`,
	Example: `  hazuki audio bgm.bw
  hazuki audio ./bgm -j 8`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		files, err := collectFiles(args)
		if err != nil {
			return err
		}
		if len(files) <= 1 {
			for _, f := range files {
				if err := extractAudio(f, nil); err != nil {
					return err
				}
			}
			return nil
		}

		workers := audioFlags.jobs
		if workers <= 0 {
			workers = runtime.NumCPU()
		}
		if workers > len(files) {
			workers = len(files)
		}

		jobs := make(chan string, workers*2)
		var outMu sync.Mutex
		var errMu sync.Mutex
		var firstErr error
		var wg sync.WaitGroup

		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				for p := range jobs {
					errMu.Lock()
					failed := firstErr != nil
					errMu.Unlock()
					if failed {
						continue
					}
					if err := extractAudio(p, &outMu); err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
					}
				}
			}()
		}

		for _, f := range files {
			jobs <- f
		}
		close(jobs)
		wg.Wait()
		return firstErr
	},
}

func extractAudio(path string, outMu *sync.Mutex) error {
	ok, err := audio.IsBgiAudioFile(path)
	if err != nil {
		return fmt.Errorf("audio: failed to probe %s: %w", path, err)
	}
	if !ok {
		if outMu != nil {
			outMu.Lock()
		}
		fmt.Fprintf(os.Stderr, "[SKIP] %s -> not a BGI audio file\n", path)
		if outMu != nil {
			outMu.Unlock()
		}
		return nil
	}
	outputPath := path + ".ogg"
	if err := audio.ExtractBgiAudioToOgg(path, outputPath); err != nil {
		return fmt.Errorf("audio: failed to extract %s: %w", path, err)
	}
	if outMu != nil {
		outMu.Lock()
	}
	fmt.Printf("%s -> %s\n", path, outputPath)
	if outMu != nil {
		outMu.Unlock()
	}
	return nil
}

func init() {
	audioCmd.Flags().IntVarP(&audioFlags.jobs, "jobs", "j", 0, "并发工作线程数（默认 0，使用全部 CPU 核心）")
}
