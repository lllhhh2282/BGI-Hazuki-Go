package cli

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/asset"
	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/cbg"
)

var imageFlags struct {
	jobs     int
	pngLevel string
}

var imageCmd = &cobra.Command{
	Use:   "img <png/cbg/dir>...",
	Short: "在 PNG 与 CBG 图片格式间转换",
	Long: `将 .png 编码为 .cbg，或将 .cbg 解码为 .png。
目录会被递归并发处理。`,
	Example: `  hazuki img image.cbg
  hazuki img image.png
  hazuki img ./cg -j 8 --png-level fast`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		level, err := parseCliPngLevel(imageFlags.pngLevel)
		if err != nil {
			return err
		}

		files, err := collectFiles(args)
		if err != nil {
			return err
		}
		if len(files) <= 1 {
			for _, f := range files {
				if err := convertImage(f, level, nil); err != nil {
					return err
				}
			}
			return nil
		}

		workers := imageFlags.jobs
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
					if err := convertImage(p, level, &outMu); err != nil {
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

func parseCliPngLevel(level string) (png.CompressionLevel, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "fast":
		return png.BestSpeed, nil
	case "default":
		return png.DefaultCompression, nil
	case "none":
		return png.NoCompression, nil
	default:
		return png.BestSpeed, fmt.Errorf("invalid --png-level %q (expected fast, default, or none)", level)
	}
}

func collectFiles(inputs []string) ([]string, error) {
	var files []string
	for _, input := range inputs {
		info, err := os.Stat(input)
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			err := filepath.WalkDir(input, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() {
					files = append(files, path)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		} else {
			files = append(files, input)
		}
	}
	return files, nil
}

func convertImage(path string, pngLevel png.CompressionLevel, outMu *sync.Mutex) error {
	ext := strings.ToLower(filepath.Ext(path))

	data, info, err := asset.ReadAssetData(path)
	if err != nil {
		return fmt.Errorf("img: failed to read %s: %w", path, err)
	}

	switch info.Kind {
	case asset.CbgImage:
		var outPath string
		if ext == ".cbg" {
			outPath = strings.TrimSuffix(path, ext) + ".png"
		} else {
			outPath = path + ".png"
		}
		if err := cbg.DecodeCbgBytesToPng(data, outPath, pngLevel); err != nil {
			return fmt.Errorf("img: failed to convert %s: %w", path, err)
		}
		if outMu != nil {
			outMu.Lock()
		}
		fmt.Printf("%s -> %s\n", path, outPath)
		if outMu != nil {
			outMu.Unlock()
		}
		return nil

	case asset.PngImage:
		img, err := cbg.LoadPng(path)
		if err != nil {
			return fmt.Errorf("img: failed to load %s: %w", path, err)
		}
		outPath := strings.TrimSuffix(path, ext) + ".cbg"
		if err := cbg.EncodeCbg(img, outPath); err != nil {
			return fmt.Errorf("img: failed to encode %s: %w", outPath, err)
		}
		if outMu != nil {
			outMu.Lock()
		}
		fmt.Printf("%s -> %s\n", path, outPath)
		if outMu != nil {
			outMu.Unlock()
		}
		return nil

	default:
		if outMu != nil {
			outMu.Lock()
		}
		fmt.Fprintf(os.Stderr, "[SKIP] %s -> not a PNG/CBG file (%s)\n", path, info.Label)
		if outMu != nil {
			outMu.Unlock()
		}
		return nil
	}
}

func init() {
	imageCmd.Flags().IntVarP(&imageFlags.jobs, "jobs", "j", 0, "并发工作线程数（默认 0，使用全部 CPU 核心）")
	imageCmd.Flags().StringVar(&imageFlags.pngLevel, "png-level", "fast", "PNG 压缩级别: fast / default / none")
}
