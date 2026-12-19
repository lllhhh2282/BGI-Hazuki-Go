package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lllhhh2282/BGI-Hazuki-Go/pkg/pipeline"
)

var unpackFlags struct {
	output   string
	decodeCP uint32
	encodeCP uint32
	jobs     int
	pngLevel string
	quiet    bool
}

var unpackCmd = &cobra.Command{
	Use:   "unpack <arc/dir>...",
	Short: "解包 ARC 档案并转换其中资源",
	Long: `递归收集输入路径中的 .arc 文件，流式并行解包到输出目录，
并自动将 CBG 图片转为 PNG、DSC 脚本提取为 .hazuki.txt、BGI 音频转为 OGG。`,
	Example: `  hazuki unpack game.arc
  hazuki unpack ./data -o ./output -j 8 --png-level fast
  hazuki unpack ./data -o ./output --decode-cp 932 --encode-cp 932`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pngMode, err := parsePngCompressionMode(unpackFlags.pngLevel)
		if err != nil {
			return err
		}

		opts := pipeline.Options{
			UnpackRoot:     unpackFlags.output,
			DecodeCodepage: unpackFlags.decodeCP,
			EncodeCodepage: unpackFlags.encodeCP,
			Workers:        unpackFlags.jobs,
			PngCompression: pngMode,
		}

		var lastProgressPrint time.Time
		const progressInterval = 50 * time.Millisecond

		cb := pipeline.Callbacks{
			OnProgress: func(p pipeline.Progress) {
				now := time.Now()
				if p.Completed < p.Total && !lastProgressPrint.IsZero() && now.Sub(lastProgressPrint) < progressInterval {
					return
				}
				lastProgressPrint = now
				fmt.Fprintf(os.Stderr, "\r[%d/%d] %s", p.Completed, p.Total, p.CurrentItem)
				if p.Completed >= p.Total {
					fmt.Fprintln(os.Stderr)
				}
			},
		}
		if !unpackFlags.quiet {
			cb.OnLog = func(line string) {
				fmt.Fprintln(os.Stderr, line)
			}
		}

		result, err := pipeline.RunFullUnpackPipeline(args, opts, cb)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "\n结果: ARC=%d, extracted=%d, processed=%d, converted=%d, skipped=%d\n",
			result.ArchiveCount, result.ExtractedCount, result.ProcessedCount, result.ConvertedCount, result.SkippedCount)
		return nil
	},
}

func parsePngCompressionMode(level string) (pipeline.PngCompressionMode, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "fast":
		return pipeline.PngFast, nil
	case "default":
		return pipeline.PngDefault, nil
	case "none":
		return pipeline.PngNone, nil
	default:
		return pipeline.PngFast, fmt.Errorf("invalid --png-level %q (expected fast, default, or none)", level)
	}
}

func init() {
	unpackCmd.Flags().StringVarP(&unpackFlags.output, "output", "o", "", "输出根目录（默认 ./unpack）")
	unpackCmd.Flags().Uint32Var(&unpackFlags.decodeCP, "decode-cp", 932, "解码代码页")
	unpackCmd.Flags().Uint32Var(&unpackFlags.encodeCP, "encode-cp", 932, "编码代码页")
	unpackCmd.Flags().IntVarP(&unpackFlags.jobs, "jobs", "j", 0, "并发工作线程数（默认 0，使用全部 CPU 核心）")
	unpackCmd.Flags().StringVar(&unpackFlags.pngLevel, "png-level", "fast", "PNG 压缩级别: fast / default / none")
	unpackCmd.Flags().BoolVarP(&unpackFlags.quiet, "quiet", "q", false, "静默模式（关闭逐文件日志以减少终端 I/O 开销）")
}
