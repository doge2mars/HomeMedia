package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

var adKeywords = []string{"sponsor", "/ad/", "/ads/", "advert", "advertisement", "/adjump", "redtraffic"}

type m3u8Seg struct {
	extinfLine string
	dur        float64
	extraTags  []string
	uri        string
}

type m3u8Block struct {
	prefixTags []string
	segs       []m3u8Seg
	totalDur   float64
}

type tsSig struct {
	Codec  string
	Width  int
	Height int
	FPS    float64
}

var adProbeClient = &http.Client{
	Timeout: 4 * time.Second,
}

func isKeywordAdURI(rawURI string) bool {
	low := strings.ToLower(rawURI)
	for _, kw := range adKeywords {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func parseExtinfDur(line string) float64 {
	rest := strings.TrimPrefix(strings.TrimSpace(line), "#EXTINF:")
	if idx := strings.IndexByte(rest, ','); idx >= 0 {
		rest = rest[:idx]
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func parseM3U8Blocks(content string) (header []string, blocks []m3u8Block, footer []string, hasDisc bool) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var cur m3u8Block
	var pendingExtinf string
	var pendingDur float64
	var pendingExtra []string
	inBody := false

	flushBlock := func() {
		if len(cur.segs) > 0 {
			blocks = append(blocks, cur)
		}
		cur = m3u8Block{}
	}

	for _, rawLine := range lines {
		trim := strings.TrimSpace(rawLine)
		if trim == "" {
			continue
		}
		if strings.Contains(trim, "#AD") {
			continue
		}
		if strings.HasPrefix(trim, "#EXT-X-DISCONTINUITY") && !strings.HasPrefix(trim, "#EXT-X-DISCONTINUITY-SEQUENCE") {
			hasDisc = true
			inBody = true
			pendingExtinf = ""
			pendingDur = 0
			pendingExtra = nil
			flushBlock()
			continue
		}
		if strings.HasPrefix(trim, "#EXT-X-ENDLIST") {
			footer = append(footer, rawLine)
			continue
		}
		if strings.HasPrefix(trim, "#EXTINF:") {
			inBody = true
			pendingExtinf = rawLine
			pendingDur = parseExtinfDur(trim)
			continue
		}
		if strings.HasPrefix(trim, "#") {
			if !inBody {
				header = append(header, rawLine)
			} else if pendingExtinf != "" {
				pendingExtra = append(pendingExtra, rawLine)
			} else {
				cur.prefixTags = append(cur.prefixTags, rawLine)
			}
			continue
		}

		// Segment URI line
		inBody = true
		if isKeywordAdURI(trim) {
			pendingExtinf = ""
			pendingDur = 0
			pendingExtra = nil
			continue
		}
		seg := m3u8Seg{
			extinfLine: pendingExtinf,
			dur:        pendingDur,
			extraTags:  pendingExtra,
			uri:        rawLine,
		}
		cur.segs = append(cur.segs, seg)
		cur.totalDur += pendingDur
		pendingExtinf = ""
		pendingDur = 0
		pendingExtra = nil
	}
	flushBlock()
	return header, blocks, footer, hasDisc
}

func renderM3U8Blocks(header []string, blocks []m3u8Block, footer []string) string {
	var out []string
	out = append(out, header...)
	for _, b := range blocks {
		out = append(out, b.prefixTags...)
		for _, s := range b.segs {
			if s.extinfLine != "" {
				out = append(out, s.extinfLine)
			}
			out = append(out, s.extraTags...)
			out = append(out, s.uri)
		}
	}
	out = append(out, footer...)
	return strings.Join(out, "\n")
}

// filterAdsFromM3U8 保留纯文本去广告接口（兼容已有调用与单元测试）。
func filterAdsFromM3U8(content string) string {
	if strings.Contains(content, "#EXT-X-STREAM-INF") {
		return content
	}
	header, blocks, footer, _ := parseM3U8Blocks(content)
	if len(blocks) == 0 && len(header) == 0 {
		return content
	}
	return renderM3U8Blocks(header, blocks, footer)
}

func resolveM3U8URI(baseURL, rawURI string) string {
	trim := strings.TrimSpace(rawURI)
	if strings.HasPrefix(trim, "http://") || strings.HasPrefix(trim, "https://") {
		return trim
	}
	b, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	u, err := b.Parse(trim)
	if err != nil {
		return ""
	}
	return u.String()
}

func blockHostAndDir(b m3u8Block, baseURL string) (host, dir string) {
	if len(b.segs) == 0 {
		return "", ""
	}
	abs := resolveM3U8URI(baseURL, b.segs[0].uri)
	u, err := url.Parse(abs)
	if err != nil {
		return "", ""
	}
	return u.Host, path.Dir(u.Path)
}

func is25FPSBlock(b m3u8Block) bool {
	if len(b.segs) == 0 {
		return false
	}
	for _, s := range b.segs {
		if s.dur <= 0 {
			return false
		}
		ticks := s.dur * 25.0
		if math.Abs(ticks-math.Round(ticks)) > 0.03 {
			return false
		}
	}
	return true
}


func isClearlyNon25FPSAd(b m3u8Block) bool {
	if len(b.segs) == 0 || len(b.segs) > 10 || b.totalDur <= 0 || b.totalDur > 45.0 {
		return false
	}
	non25 := 0
	for _, s := range b.segs {
		ticks := s.dur * 25.0
		if math.Abs(ticks-math.Round(ticks)) > 0.08 {
			non25++
		}
	}
	return non25 >= 2 || (len(b.segs) == 1 && non25 == 1)
}

func selectSuspectBlocks(blocks []m3u8Block, baseURL string) (refIdx int, suspects []int) {
	if len(blocks) < 2 {
		return -1, nil
	}
	refIdx = 0
	for i := 1; i < len(blocks); i++ {
		if blocks[i].totalDur > blocks[refIdx].totalDur ||
			(blocks[i].totalDur == blocks[refIdx].totalDur && len(blocks[i].segs) > len(blocks[refIdx].segs)) {
			refIdx = i
		}
	}
	// 计算最常见的分片数（用于识别如 ffzy 每 5 片切一次的反爬结构）
	freq := make(map[int]int)
	modeSegs := 0
	modeCount := 0
	for _, b := range blocks {
		n := len(b.segs)
		freq[n]++
		if freq[n] > modeCount {
			modeCount = freq[n]
			modeSegs = n
		}
	}
	refHost, refDir := blockHostAndDir(blocks[refIdx], baseURL)
	ref25 := is25FPSBlock(blocks[refIdx])

	for i, b := range blocks {
		if i == refIdx || len(b.segs) == 0 {
			continue
		}
		// 超过 60 秒且超过 12 个分片的片段不视作短插播广告
		if b.totalDur > 60.0 || len(b.segs) > 12 {
			continue
		}
		h, d := blockHostAndDir(b, baseURL)
		diffLoc := (h != "" && refHost != "" && (h != refHost || d != refDir))

		if len(blocks) <= 8 {
			suspects = append(suspects, i)
			continue
		}
		// 高频 discontinuity 源：只探测分片数少于众数、路径不同、或帧率刻度明显偏离基准块的短块
		if len(b.segs) < modeSegs && b.totalDur <= 45.0 {
			suspects = append(suspects, i)
			continue
		}
		if diffLoc && b.totalDur <= 45.0 {
			suspects = append(suspects, i)
			continue
		}
		if ref25 && !is25FPSBlock(b) && b.totalDur <= 45.0 {
			suspects = append(suspects, i)
		}
	}
	if len(suspects) > 8 {
		suspects = suspects[:8]
	}
	return refIdx, suspects
}

// filterAdsFromM3U8WithProbe 结合结构分块与 TS 头部媒体参数探测剔除匿名贴片广告。
func filterAdsFromM3U8WithProbe(ctx context.Context, content, baseURL string, isLive bool) string {
	if isLive || strings.Contains(content, "#EXT-X-STREAM-INF") {
		return filterAdsFromM3U8(content)
	}
	header, blocks, footer, hasDisc := parseM3U8Blocks(content)
	if len(blocks) == 0 && len(header) == 0 {
		return content
	}
	if !hasDisc || len(blocks) < 2 {
		return renderM3U8Blocks(header, blocks, footer)
	}

	refIdx, suspects := selectSuspectBlocks(blocks, baseURL)
	if refIdx < 0 || len(suspects) == 0 {
		return renderM3U8Blocks(header, blocks, footer)
	}

	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	// 并发探测基准块和所有可疑短块的首个分片
	targets := append([]int{refIdx}, suspects...)
	sigs := make(map[int]tsSig, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, idx := range targets {
		segURL := resolveM3U8URI(baseURL, blocks[idx].segs[0].uri)
		if segURL == "" {
			continue
		}
		if _, err := validateProxyURL(segURL); err != nil {
			continue
		}
		wg.Add(1)
		go func(blockIdx int, u string) {
			defer wg.Done()
			if sig, ok := probeTSSignature(probeCtx, u); ok {
				mu.Lock()
				sigs[blockIdx] = sig
				mu.Unlock()
			}
		}(idx, segURL)
	}
	wg.Wait()

	refSig := sigs[refIdx]
	refHost, refDir := blockHostAndDir(blocks[refIdx], baseURL)
	refStrict25 := len(blocks[refIdx].segs) >= 20 && is25FPSBlock(blocks[refIdx])
	drop := make(map[int]bool, len(suspects))
	for _, idx := range suspects {
		b := blocks[idx]
		h, d := blockHostAndDir(b, baseURL)
		// 1) 跨域名或不同目录的短插播块（常见 CDN 拼接广告）
		if h != "" && refHost != "" && (h != refHost || d != refDir) && b.totalDur <= 45.0 {
			drop[idx] = true
			continue
		}
		// 2) 媒体参数与正片基准块不一致（分辨率 / 编码 / 帧率明显不同）
		candSig, ok := sigs[idx]
		if ok && refSig.Width > 0 && candSig.Width > 0 {
			if candSig.Width != refSig.Width || candSig.Height != refSig.Height {
				drop[idx] = true
				continue
			}
			if refSig.Codec != "" && candSig.Codec != "" && candSig.Codec != refSig.Codec {
				drop[idx] = true
				continue
			}
			if refSig.FPS > 0 && candSig.FPS > 0 && math.Abs(refSig.FPS-candSig.FPS) > 1.5 {
				drop[idx] = true
				continue
			}
		}
		// 3) 纯文本异帧率兜底：若基准正片严格符合 25fps，探针超时时仍剔除 30fps 刻度短广告块
		if refStrict25 && isClearlyNon25FPSAd(b) {
			drop[idx] = true
		}
	}

	if len(drop) == 0 {
		return renderM3U8Blocks(header, blocks, footer)
	}
	kept := make([]m3u8Block, 0, len(blocks)-len(drop))
	for i, b := range blocks {
		if !drop[i] {
			kept = append(kept, b)
		}
	}
	return renderM3U8Blocks(header, kept, footer)
}

func probeTSSignature(ctx context.Context, segURL string) (tsSig, bool) {
	req, err := http.NewRequestWithContext(ctx, "GET", segURL, nil)
	if err != nil {
		return tsSig{}, false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 HomeMedia/0.1")
	req.Header.Set("Range", "bytes=0-65535")
	resp, err := adProbeClient.Do(req)
	if err != nil {
		return tsSig{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return tsSig{}, false
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil && len(buf) < 188 {
		return tsSig{}, false
	}
	return parseTSSignature(buf)
}

// parseTSSignature 从 MPEG-TS 字节流中提取视频流的编码格式、分辨率和帧率。
func parseTSSignature(data []byte) (tsSig, bool) {
	const pktSize = 188
	start := -1
	for i := 0; i+pktSize*2 < len(data); i++ {
		if data[i] == 0x47 && data[i+pktSize] == 0x47 && data[i+pktSize*2] == 0x47 {
			start = i
			break
		}
	}
	if start < 0 {
		return tsSig{}, false
	}

	pmtPID := -1
	videoPID := -1
	videoCodec := ""
	var esBuf []byte

	for off := start; off+pktSize <= len(data); off += pktSize {
		pkt := data[off : off+pktSize]
		if pkt[0] != 0x47 {
			continue
		}
		pusi := (pkt[1] & 0x40) != 0
		pid := int(pkt[1]&0x1F)<<8 | int(pkt[2])
		afc := (pkt[3] >> 4) & 0x03
		if afc == 0 || afc == 2 {
			continue
		}
		pos := 4
		if afc == 3 {
			afLen := int(pkt[4])
			pos += 1 + afLen
		}
		if pos >= pktSize {
			continue
		}
		payload := pkt[pos:]

		if pid == 0 && pmtPID < 0 {
			if p := parsePAT(payload, pusi); p > 0 {
				pmtPID = p
			}
			continue
		}
		if pid == pmtPID && pmtPID > 0 && videoPID < 0 {
			if vp, vc := parsePMT(payload, pusi); vp > 0 {
				videoPID = vp
				videoCodec = vc
			}
			continue
		}
		if pid == videoPID && videoPID > 0 {
			if pusi && len(payload) >= 9 && payload[0] == 0x00 && payload[1] == 0x00 && payload[2] == 0x01 {
				hdrLen := int(payload[8])
				if 9+hdrLen <= len(payload) {
					payload = payload[9+hdrLen:]
				} else {
					payload = nil
				}
			}
			if len(payload) > 0 {
				esBuf = append(esBuf, payload...)
				if sig, ok := extractVideoSigFromES(esBuf, videoCodec); ok {
					return sig, true
				}
			}
		}
	}
	if videoCodec != "" && len(esBuf) > 0 {
		return extractVideoSigFromES(esBuf, videoCodec)
	}
	return tsSig{}, false
}

func parsePAT(payload []byte, pusi bool) int {
	pos := 0
	if pusi {
		if len(payload) < 1 {
			return -1
		}
		pos += 1 + int(payload[0])
	}
	if pos+8 >= len(payload) || payload[pos] != 0x00 {
		return -1
	}
	secLen := int(payload[pos+1]&0x0F)<<8 | int(payload[pos+2])
	end := pos + 3 + secLen - 4
	if end > len(payload) {
		end = len(payload)
	}
	for p := pos + 8; p+4 <= end; p += 4 {
		progNum := int(payload[p])<<8 | int(payload[p+1])
		pid := int(payload[p+2]&0x1F)<<8 | int(payload[p+3])
		if progNum != 0 {
			return pid
		}
	}
	return -1
}

func parsePMT(payload []byte, pusi bool) (videoPID int, codec string) {
	pos := 0
	if pusi {
		if len(payload) < 1 {
			return -1, ""
		}
		pos += 1 + int(payload[0])
	}
	if pos+12 >= len(payload) || payload[pos] != 0x02 {
		return -1, ""
	}
	secLen := int(payload[pos+1]&0x0F)<<8 | int(payload[pos+2])
	end := pos + 3 + secLen - 4
	if end > len(payload) {
		end = len(payload)
	}
	progInfoLen := int(payload[pos+10]&0x0F)<<8 | int(payload[pos+11])
	p := pos + 12 + progInfoLen
	for p+5 <= end {
		st := payload[p]
		ep := int(payload[p+1]&0x1F)<<8 | int(payload[p+2])
		esInfoLen := int(payload[p+3]&0x0F)<<8 | int(payload[p+4])
		p += 5 + esInfoLen
		switch st {
		case 0x1B:
			return ep, "h264"
		case 0x24:
			return ep, "hevc"
		}
	}
	return -1, ""
}

func extractVideoSigFromES(es []byte, codec string) (tsSig, bool) {
	// 扫描 Annex-B 起始码 0x00 0x00 0x01
	var starts []int
	for i := 0; i+3 < len(es); i++ {
		if es[i] == 0x00 && es[i+1] == 0x00 && es[i+2] == 0x01 {
			starts = append(starts, i+3)
		}
	}
	for idx, s := range starts {
		end := len(es)
		if idx+1 < len(starts) {
			end = starts[idx+1] - 3
			if end > s && es[end-1] == 0x00 {
				end--
			}
		}
		if s >= end {
			continue
		}
		nalu := es[s:end]
		if codec == "h264" && (nalu[0]&0x1F) == 7 {
			if w, h, fps, ok := parseH264SPS(nalu); ok {
				return tsSig{Codec: "h264", Width: w, Height: h, FPS: fps}, true
			}
		}
		if codec == "hevc" && ((nalu[0]>>1)&0x3F) == 33 {
			if w, h, fps, ok := parseHEVCSPS(nalu); ok {
				return tsSig{Codec: "hevc", Width: w, Height: h, FPS: fps}, true
			}
		}
	}
	return tsSig{}, false
}

func removeEmulationBytes(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		if i+2 < len(in) && in[i] == 0x00 && in[i+1] == 0x00 && in[i+2] == 0x03 {
			out = append(out, 0x00, 0x00)
			i += 2
			continue
		}
		out = append(out, in[i])
	}
	return out
}

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) readBit() (uint32, bool) {
	if r.pos >= len(r.b)*8 {
		return 0, false
	}
	byteIdx := r.pos / 8
	bitIdx := 7 - (r.pos % 8)
	r.pos++
	return uint32((r.b[byteIdx] >> bitIdx) & 1), true
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	var v uint32
	for i := 0; i < n; i++ {
		bit, ok := r.readBit()
		if !ok {
			return 0, false
		}
		v = (v << 1) | bit
	}
	return v, true
}

func (r *bitReader) readUE() (uint32, bool) {
	zeros := 0
	for {
		bit, ok := r.readBit()
		if !ok {
			return 0, false
		}
		if bit == 1 {
			break
		}
		zeros++
		if zeros > 30 {
			return 0, false
		}
	}
	if zeros == 0 {
		return 0, true
	}
	rest, ok := r.readBits(zeros)
	if !ok {
		return 0, false
	}
	return (1 << zeros) - 1 + rest, true
}

func (r *bitReader) readSE() (int32, bool) {
	u, ok := r.readUE()
	if !ok {
		return 0, false
	}
	if u%2 == 0 {
		return -int32(u / 2), true
	}
	return int32((u + 1) / 2), true
}

func parseH264SPS(nalu []byte) (width, height int, fps float64, ok bool) {
	if len(nalu) < 4 {
		return 0, 0, 0, false
	}
	rbsp := removeEmulationBytes(nalu[1:])
	if len(rbsp) < 3 {
		return 0, 0, 0, false
	}
	br := &bitReader{b: rbsp}
	profileIDC, ok1 := br.readBits(8)
	_, ok2 := br.readBits(16) // constraint flags + level_idc
	if !ok1 || !ok2 {
		return 0, 0, 0, false
	}
	if _, ok := br.readUE(); !ok { // seq_parameter_set_id
		return 0, 0, 0, false
	}
	chromaFormatIDC := uint32(1)
	if profileIDC == 100 || profileIDC == 110 || profileIDC == 122 || profileIDC == 244 ||
		profileIDC == 44 || profileIDC == 83 || profileIDC == 86 || profileIDC == 118 ||
		profileIDC == 128 || profileIDC == 138 || profileIDC == 139 || profileIDC == 134 {
		cf, ok := br.readUE()
		if !ok {
			return 0, 0, 0, false
		}
		chromaFormatIDC = cf
		if chromaFormatIDC == 3 {
			if _, ok := br.readBit(); !ok {
				return 0, 0, 0, false
			}
		}
		if _, ok := br.readUE(); !ok {
			return 0, 0, 0, false
		}
		if _, ok := br.readUE(); !ok {
			return 0, 0, 0, false
		}
		if _, ok := br.readBit(); !ok {
			return 0, 0, 0, false
		}
		seqScalingPresent, ok := br.readBit()
		if !ok {
			return 0, 0, 0, false
		}
		if seqScalingPresent == 1 {
			cnt := 8
			if chromaFormatIDC == 3 {
				cnt = 12
			}
			for i := 0; i < cnt; i++ {
				present, ok := br.readBit()
				if !ok {
					return 0, 0, 0, false
				}
				if present == 1 {
					sz := 16
					if i >= 6 {
						sz = 64
					}
					lastScale, nextScale := int32(8), int32(8)
					for j := 0; j < sz; j++ {
						if nextScale != 0 {
							delta, ok := br.readSE()
							if !ok {
								return 0, 0, 0, false
							}
							nextScale = (lastScale + delta + 256) % 256
						}
						if nextScale != 0 {
							lastScale = nextScale
						}
					}
				}
			}
		}
	}
	if _, ok := br.readUE(); !ok { // log2_max_frame_num_minus4
		return 0, 0, 0, false
	}
	pocType, ok := br.readUE()
	if !ok {
		return 0, 0, 0, false
	}
	switch pocType {
	case 0:
		if _, ok := br.readUE(); !ok {
			return 0, 0, 0, false
		}
	case 1:
		if _, ok := br.readBit(); !ok {
			return 0, 0, 0, false
		}
		if _, ok := br.readSE(); !ok {
			return 0, 0, 0, false
		}
		if _, ok := br.readSE(); !ok {
			return 0, 0, 0, false
		}
		n, ok := br.readUE()
		if !ok {
			return 0, 0, 0, false
		}
		for i := uint32(0); i < n; i++ {
			if _, ok := br.readSE(); !ok {
				return 0, 0, 0, false
			}
		}
	}
	if _, ok := br.readUE(); !ok { // max_num_ref_frames
		return 0, 0, 0, false
	}
	if _, ok := br.readBit(); !ok { // gaps_in_frame_num_value_allowed_flag
		return 0, 0, 0, false
	}
	picW, ok1 := br.readUE()
	picH, ok2 := br.readUE()
	if !ok1 || !ok2 {
		return 0, 0, 0, false
	}
	frameMbsOnly, ok := br.readBit()
	if !ok {
		return 0, 0, 0, false
	}
	if frameMbsOnly == 0 {
		if _, ok := br.readBit(); !ok {
			return 0, 0, 0, false
		}
	}
	if _, ok := br.readBit(); !ok { // direct_8x8_inference_flag
		return 0, 0, 0, false
	}
	cropFlag, ok := br.readBit()
	if !ok {
		return 0, 0, 0, false
	}
	var cL, cR, cT, cB uint32
	if cropFlag == 1 {
		cL, _ = br.readUE()
		cR, _ = br.readUE()
		cT, _ = br.readUE()
		cB, _ = br.readUE()
	}
	subW, subH := uint32(2), uint32(2)
	if chromaFormatIDC == 0 {
		subW, subH = 1, 1
	} else if chromaFormatIDC == 2 {
		subW, subH = 2, 1
	} else if chromaFormatIDC == 3 {
		subW, subH = 1, 1
	}
	cropUnitX := subW
	cropUnitY := subH * (2 - frameMbsOnly)
	width = int((picW+1)*16 - (cL+cR)*cropUnitX)
	height = int((2-frameMbsOnly)*(picH+1)*16 - (cT+cB)*cropUnitY)
	if width <= 0 || height <= 0 {
		return 0, 0, 0, false
	}

	// 可选解析 VUI timing_info 获取帧率
	vuiPresent, ok := br.readBit()
	if ok && vuiPresent == 1 {
		if aspectPresent, ok := br.readBit(); ok && aspectPresent == 1 {
			if idc, ok := br.readBits(8); ok && idc == 255 {
				_, _ = br.readBits(32)
			}
		}
		if overscan, ok := br.readBit(); ok && overscan == 1 {
			_, _ = br.readBit()
		}
		if sigType, ok := br.readBit(); ok && sigType == 1 {
			_, _ = br.readBits(4)
			if colDesc, ok := br.readBit(); ok && colDesc == 1 {
				_, _ = br.readBits(24)
			}
		}
		if chromaLoc, ok := br.readBit(); ok && chromaLoc == 1 {
			_, _ = br.readUE()
			_, _ = br.readUE()
		}
		if timingPresent, ok := br.readBit(); ok && timingPresent == 1 {
			numUnits, ok1 := br.readBits(32)
			timeScale, ok2 := br.readBits(32)
			if ok1 && ok2 && numUnits > 0 && timeScale > 0 {
				fps = float64(timeScale) / (2.0 * float64(numUnits))
			}
		}
	}
	return width, height, fps, true
}

func parseHEVCSPS(nalu []byte) (width, height int, fps float64, ok bool) {
	if len(nalu) < 4 {
		return 0, 0, 0, false
	}
	rbsp := removeEmulationBytes(nalu[2:])
	br := &bitReader{b: rbsp}
	if _, ok := br.readBits(4); !ok { // sps_video_parameter_set_id
		return 0, 0, 0, false
	}
	maxSubLayersMinus1, ok := br.readBits(3)
	if !ok {
		return 0, 0, 0, false
	}
	if _, ok := br.readBit(); !ok { // sps_temporal_id_nesting_flag
		return 0, 0, 0, false
	}
	// profile_tier_level
	if _, ok := br.readBits(88); !ok {
		return 0, 0, 0, false
	}
	if _, ok := br.readBits(8); !ok { // general_level_idc
		return 0, 0, 0, false
	}
	subProf := make([]uint32, maxSubLayersMinus1)
	subLvl := make([]uint32, maxSubLayersMinus1)
	for i := uint32(0); i < maxSubLayersMinus1; i++ {
		subProf[i], _ = br.readBit()
		subLvl[i], _ = br.readBit()
	}
	if maxSubLayersMinus1 > 0 {
		for i := maxSubLayersMinus1; i < 8; i++ {
			_, _ = br.readBits(2)
		}
	}
	for i := uint32(0); i < maxSubLayersMinus1; i++ {
		if subProf[i] == 1 {
			_, _ = br.readBits(88)
		}
		if subLvl[i] == 1 {
			_, _ = br.readBits(8)
		}
	}
	if _, ok := br.readUE(); !ok { // sps_seq_parameter_set_id
		return 0, 0, 0, false
	}
	cf, ok := br.readUE()
	if !ok {
		return 0, 0, 0, false
	}
	if cf == 3 {
		_, _ = br.readBit()
	}
	w, ok1 := br.readUE()
	h, ok2 := br.readUE()
	if !ok1 || !ok2 || w == 0 || h == 0 {
		return 0, 0, 0, false
	}
	return int(w), int(h), 0, true
}
