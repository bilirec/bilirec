package subtitle

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"

	"github.com/bilirec/bilirec/pkg/ds"
	"github.com/bilirec/bilirec/pkg/flv"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/utils"
)

const subtitleQueueMaxBytes = 4 << 20

// accessUnit 表示一帧视频在字幕管线里的最小单位：带 PTS 的 NAL 字节块。
// NALs 的封装格式因来源而异，后续 SEI 扫描会先判断 AVCC 还是 Annex-B。
type accessUnit struct {
	PTSMs int64
	// ptsKnown 標示 PTSMs 是否來自真實解析（目前只有 .ts 會是 false：PES 頭尚未到達，
	// 或嵌入式字幕 chunk 還沒有可依附的 PTS）。FLV/fMP4 的時間戳總是由 tag/trun 給出，
	// 維持 false 不影響它們的 baseMs=0 行為。
	ptsKnown bool
	Codec    flv.VideoKind
	// AVCC：4 字节大端长度 + NAL 体，可连续多个 NAL。
	// Annex-B：0x000001 / 0x00000001 起始码分隔的 NAL（HLS TS 的 PES 负载常见）。
	NALs []byte
}

// NewPipelineProcessor records AI subtitles into a .vtt sidecar beside videoPath.
func (s *Service) NewPipelineProcessor(videoPath string) *pipeline.ProcessorInfo[[]byte] {
	return pipeline.NewProcessorInfo(
		"subtitle-writer",
		&segmentProcessor{
			svc:       s,
			videoPath: videoPath,
			ext:       filepath.Ext(videoPath),
		},
	)
}

type segmentProcessor struct {
	svc       *Service
	videoPath string
	ext       string
	seg       *segmentWriter
	q         *ds.ChunkQueue[queuedChunk]
	done      chan struct{}

	drops atomic.Uint64
	gap   atomic.Bool
}

type fmp4Scratch struct {
	st fmp4State
}

type tsScratch struct {
	videoPID uint16
	codec    flv.VideoKind
	pesBuf   []byte
	pesPTS   uint64
	ptsKnown bool
	havePES  bool
}

type queuedChunk struct {
	data []byte
	gap  bool
}

func applyChunkGap(sc *tsScratch) {
	sc.pesBuf = nil
	sc.pesPTS = 0
	sc.ptsKnown = false
	sc.havePES = false
}

func (p *segmentProcessor) Open(_ context.Context, _ logger.Logger) error {
	p.seg = newSegmentWriter(p.svc, p.videoPath)
	p.q = ds.NewChunkQueue(subtitleQueueMaxBytes,
		func(c queuedChunk) int { return len(c.data) },
		ds.AllowOversizeWhenEmpty(),
	)
	p.done = make(chan struct{})
	p.svc.idle.Add(1)
	p.svc.track(p.videoPath, p.done)
	go p.consume(p.q)
	return nil
}

// Process 透传原始录制字节；扫描在 consume goroutine 中异步进行（不修改 data）。
func (p *segmentProcessor) Process(_ context.Context, _ logger.Logger, data []byte) ([]byte, error) {
	if p.q == nil || len(data) == 0 {
		return data, nil
	}
	if !p.q.CanTake(len(data)) {
		if p.drops.Add(1) == 1 {
			log.Warnf("字幕扫描队列已满 path=%s chunk=%d queued=%d",
				p.videoPath, len(data), p.q.QueuedBytes())
		}
		p.gap.Store(true)
		return data, nil
	}
	owned := append([]byte(nil), data...)
	p.q.Push(queuedChunk{data: owned, gap: p.gap.Swap(false)})
	return data, nil
}

func (p *segmentProcessor) Close() error {
	if p.q != nil {
		p.q.Close()
		p.q = nil
	}
	return nil
}

func (p *segmentProcessor) consume(q *ds.ChunkQueue[queuedChunk]) {
	var fmp4 fmp4Scratch
	var ts tsScratch
	// cleanup 每次退出（正常/panic）都要执行；defer LIFO：RecoverPanic 先于
	// cleanup 运行，先接住 panic 记录堆栈，再让 cleanup 在已恢复状态下执行。
	// 注意 RecoverPanic 必须是“被 defer 的函数”直接调用，不能包进下面的
	// closure 里，否则 recover() 取不到 panic。
	defer func() {
		if p.ext == ".ts" {
			if au, ok := flushTSPES(&ts); ok {
				p.seg.enqueueFromAccessUnit(au)
			}
		}
		drops := p.drops.Load()
		if drops > 0 {
			log.Warnf("字幕扫描本段丢弃 chunk 数 path=%s drops=%d", p.videoPath, drops)
		}
		p.seg.finish()
		cues := 0
		wrote := false
		if p.seg != nil {
			cues = len(p.seg.cues)
			wrote = p.seg.wrote
		}
		if wrote {
			log.Infof("字幕已写入 path=%s cues=%d drops=%d vtt=%s",
				p.videoPath, cues, drops, utils.SidecarPathForVideo(p.videoPath, ".vtt"))
		} else {
			log.Infof("字幕扫描结束 path=%s cues=%d drops=%d 未写入 vtt",
				p.videoPath, cues, drops)
		}
		close(p.done)
		p.svc.untrack(p.videoPath, p.done)
		p.svc.idle.Done()
	}()
	defer log.RecoverPanic(fmt.Sprintf("subtitle scan（path=%s）", p.videoPath))
	for {
		item, ok := q.Pop()
		if !ok {
			break
		}
		if item.gap && p.ext == ".ts" {
			applyChunkGap(&ts)
		}
		switch p.ext {
		case ".flv":
			for _, au := range accessUnitsFromFLVChunk(item.data) {
				p.seg.enqueueFromAccessUnit(au)
			}
		case ".fmp4":
			for _, au := range accessUnitsFromFMP4Chunk(item.data, &fmp4.st) {
				p.seg.enqueueFromAccessUnit(au)
			}
		case ".ts":
			for _, au := range accessUnitsFromTSChunk(item.data, &ts) {
				p.seg.enqueueFromAccessUnit(au)
			}
		}
	}
}
