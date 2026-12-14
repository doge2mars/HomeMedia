package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// buildTestTS 构造包含 PAT + PMT + H.264 SPS 的最小合法 MPEG-TS 字节流。
func buildTestTS(spsNALU []byte) []byte {
	pkt := func(pid int, pusi bool, payload []byte) []byte {
		b := make([]byte, 188)
		for i := range b {
			b[i] = 0xFF
		}
		b[0] = 0x47
		b[1] = byte((pid >> 8) & 0x1F)
		if pusi {
			b[1] |= 0x40
		}
		b[2] = byte(pid & 0xFF)
		b[3] = 0x10 // payload only
		copy(b[4:], payload)
		return b
	}

	// PAT (PID 0): table_id=0, section_len=13, program 1 -> PMT PID 0x100
	pat := []byte{
		0x00,       // pointer_field
		0x00,       // table_id
		0xB0, 0x0D, // section_length = 13
		0x00, 0x01, // transport_stream_id
		0xC1, 0x00, 0x00,
		0x00, 0x01, // program_number = 1
		0xE1, 0x00, // PMT PID = 0x100
		0x00, 0x00, 0x00, 0x00,
	}

	// PMT (PID 0x100): stream_type=0x1B (H264), elementary_PID=0x101
	pmt := []byte{
		0x00,       // pointer_field
		0x02,       // table_id
		0xB0, 0x12, // section_length = 18
		0x00, 0x01, // program_number = 1
		0xC1, 0x00, 0x00,
		0xE1, 0x01, // PCR PID
		0xF0, 0x00, // program_info_length = 0
		0x1B,       // H.264
		0xE1, 0x01, // video PID = 0x101
		0xF0, 0x00, // ES_info_length = 0
		0x00, 0x00, 0x00, 0x00,
	}

	// PES (PID 0x101): PES header + Annex-B start code + SPS NALU
	pes := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x00, 0x00}
	pes = append(pes, 0x00, 0x00, 0x00, 0x01)
	pes = append(pes, spsNALU...)

	var out []byte
	out = append(out, pkt(0x0000, true, pat)...)
	out = append(out, pkt(0x0100, true, pmt)...)
	out = append(out, pkt(0x0101, true, pes)...)
	return out
}

// 1280x536 baseline/main SPS（无 VUI），25fps 由上层或 1920x1080 区分
// 1920x1080 SPS: pic_width_in_mbs_minus1=119, pic_height_in_map_units_minus1=67, crop_bottom=4 -> 1920x1080
type bitWriter struct {
	bytes []byte
	bit   int
}

func (w *bitWriter) writeBit(b uint32) {
	if w.bit%8 == 0 {
		w.bytes = append(w.bytes, 0)
	}
	if b&1 == 1 {
		w.bytes[len(w.bytes)-1] |= 1 << (7 - (w.bit % 8))
	}
	w.bit++
}

func (w *bitWriter) writeBits(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		w.writeBit((v >> i) & 1)
	}
}

func (w *bitWriter) writeUE(v uint32) {
	code := v + 1
	bits := 0
	for x := code; x > 0; x >>= 1 {
		bits++
	}
	for i := 0; i < bits-1; i++ {
		w.writeBit(0)
	}
	w.writeBits(code, bits)
}

func makeH264SPS(width, height int, fps float64) []byte {
	bw := &bitWriter{}
	bw.writeBits(66, 8) // Baseline profile
	bw.writeBits(0, 8)  // constraints
	bw.writeBits(31, 8) // level 3.1
	bw.writeUE(0)       // sps_id
	bw.writeUE(0)       // log2_max_frame_num_minus4
	bw.writeUE(0)       // poc_type
	bw.writeUE(0)       // log2_max_poc_lsb_minus4
	bw.writeUE(2)       // max_num_ref_frames
	bw.writeBit(0)      // gaps_in_frame_num

	mbW := (width + 15) / 16
	mbH := (height + 15) / 16
	bw.writeUE(uint32(mbW - 1))
	bw.writeUE(uint32(mbH - 1))
	bw.writeBit(1) // frame_mbs_only_flag
	bw.writeBit(1) // direct_8x8_inference_flag

	cropR := (mbW*16 - width) / 2
	cropB := (mbH*16 - height) / 2
	if cropR > 0 || cropB > 0 {
		bw.writeBit(1)
		bw.writeUE(0)
		bw.writeUE(uint32(cropR))
		bw.writeUE(0)
		bw.writeUE(uint32(cropB))
	} else {
		bw.writeBit(0)
	}

	if fps > 0 {
		bw.writeBit(1) // vui_parameters_present_flag
		bw.writeBit(0) // aspect_ratio
		bw.writeBit(0) // overscan
		bw.writeBit(0) // video_signal_type
		bw.writeBit(0) // chroma_loc
		bw.writeBit(1) // timing_info_present_flag
		bw.writeBits(1000, 32)
		bw.writeBits(uint32(fps*2000), 32)
	} else {
		bw.writeBit(0)
	}
	bw.writeBit(1) // rbsp trailing stop bit
	return append([]byte{0x67}, bw.bytes...)
}

func TestFilterAdsKeywordAndTags(t *testing.T) {
	m3u8 := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-TARGETDURATION:10",
		"#EXTINF:4.0,",
		"main_01.ts",
		"#EXT-X-DISCONTINUITY",
		"#AD",
		"#EXTINF:5.0,",
		"https://cdn.example.com/ads/promo.ts",
		"#EXT-X-DISCONTINUITY",
		"#EXTINF:4.0,",
		"main_02.ts",
		"#EXT-X-ENDLIST",
	}, "\n")
	got := filterAdsFromM3U8(m3u8)
	if strings.Contains(got, "promo.ts") || strings.Contains(got, "#AD") || strings.Contains(got, "#EXT-X-DISCONTINUITY") {
		t.Fatalf("expected ad & tags removed, got:\n%s", got)
	}
	if !strings.Contains(got, "main_01.ts") || !strings.Contains(got, "main_02.ts") {
		t.Fatalf("expected main segments kept, got:\n%s", got)
	}
}

func TestParseTSSignatureH264(t *testing.T) {
	ts := buildTestTS(makeH264SPS(1280, 536, 25))
	sig, ok := parseTSSignature(ts)
	if !ok {
		t.Fatalf("expected TS signature parsed")
	}
	if sig.Codec != "h264" || sig.Width != 1280 || sig.Height != 536 || sig.FPS != 25 {
		t.Fatalf("unexpected sig: %+v", sig)
	}
}

func TestFilterAdsWithProbe_FFZYPattern(t *testing.T) {
	mainTS := buildTestTS(makeH264SPS(1280, 536, 25))
	adTS := buildTestTS(makeH264SPS(1920, 1080, 30))

	var mainHits, adHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		if strings.Contains(r.URL.Path, "ad_") {
			atomic.AddInt32(&adHits, 1)
			_, _ = w.Write(adTS)
			return
		}
		atomic.AddInt32(&mainHits, 1)
		_, _ = w.Write(mainTS)
	}))
	defer srv.Close()

	// 模拟 ffzy：8 个 5-分片正片块 + 1 个 10-分片正片基准块 + 1 个 3-分片广告块
	var lines []string
	lines = append(lines, "#EXTM3U", "#EXT-X-TARGETDURATION:8")
	// 10-分片基准正片块
	for i := 0; i < 10; i++ {
		lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("main_ref_%d.ts", i))
	}
	// 8 个 5-分片正常正片块（不应触发探测，更不能误删）
	for b := 0; b < 8; b++ {
		lines = append(lines, "#EXT-X-DISCONTINUITY")
		for i := 0; i < 5; i++ {
			lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("main_b%d_%d.ts", b, i))
		}
	}
	// 1 个 3-分片 1920x1080 30fps 贴片广告块
	lines = append(lines, "#EXT-X-DISCONTINUITY")
	lines = append(lines, "#EXTINF:4.867,", "ad_0.ts")
	lines = append(lines, "#EXTINF:3.333,", "ad_1.ts")
	lines = append(lines, "#EXTINF:5.600,", "ad_2.ts")
	// 尾段 5-分片正片块
	lines = append(lines, "#EXT-X-DISCONTINUITY")
	for i := 0; i < 5; i++ {
		lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("main_tail_%d.ts", i))
	}
	lines = append(lines, "#EXT-X-ENDLIST")

	out := filterAdsFromM3U8WithProbe(context.Background(), strings.Join(lines, "\n"), srv.URL+"/3000k/hls/mixed.m3u8", false)
	for i := 0; i < 3; i++ {
		if strings.Contains(out, fmt.Sprintf("ad_%d.ts", i)) {
			t.Fatalf("ad segment ad_%d.ts should have been stripped", i)
		}
	}
	if !strings.Contains(out, "main_b0_0.ts") || !strings.Contains(out, "main_tail_4.ts") {
		t.Fatalf("main segments were falsely stripped")
	}
	if got := atomic.LoadInt32(&mainHits); got != 1 {
		t.Fatalf("expected only 1 probe hit on ref main block, got %d", got)
	}
	if got := atomic.LoadInt32(&adHits); got != 1 {
		t.Fatalf("expected 1 probe hit on ad block, got %d", got)
	}
}

func TestFilterAdsWithProbe_CrossPathAndLiveBypass(t *testing.T) {
	m3u8 := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-TARGETDURATION:10",
		"#EXTINF:10.0,", "https://cdn-main.example.com/vod/1/001.ts",
		"#EXTINF:10.0,", "https://cdn-main.example.com/vod/1/002.ts",
		"#EXTINF:10.0,", "https://cdn-main.example.com/vod/1/003.ts",
		"#EXT-X-DISCONTINUITY",
		"#EXTINF:5.0,", "https://cdn-ad.example.com/promo/x1.ts",
		"#EXTINF:5.0,", "https://cdn-ad.example.com/promo/x2.ts",
		"#EXT-X-ENDLIST",
	}, "\n")

	vodOut := filterAdsFromM3U8WithProbe(context.Background(), m3u8, "https://cdn-main.example.com/vod/1/index.m3u8", false)
	if strings.Contains(vodOut, "cdn-ad.example.com") {
		t.Fatalf("expected cross-host short block stripped in VOD mode, got:\n%s", vodOut)
	}
	if !strings.Contains(vodOut, "003.ts") {
		t.Fatalf("expected main segments preserved")
	}

	liveOut := filterAdsFromM3U8WithProbe(context.Background(), m3u8, "https://cdn-main.example.com/vod/1/index.m3u8", true)
	if !strings.Contains(liveOut, "cdn-ad.example.com") {
		t.Fatalf("live stream should not strip blocks via VOD probe")
	}
}

func TestFilterAdsWithProbe_TimeoutFallback25FPS(t *testing.T) {
	// 模拟上游 TS 探针全部返回 504（等效超时失败），验证 25fps 正片 + 30fps 短广告仍能被纯文本兜底剔除
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer srv.Close()

	var lines []string
	lines = append(lines, "#EXTM3U", "#EXT-X-TARGETDURATION:8")
	for i := 0; i < 25; i++ {
		lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("main_0_%d.ts", i))
	}
	lines = append(lines, "#EXT-X-DISCONTINUITY")
	lines = append(lines, "#EXTINF:4.866667,", "ad_0.ts")
	lines = append(lines, "#EXTINF:3.333333,", "ad_1.ts")
	lines = append(lines, "#EXTINF:5.600000,", "ad_2.ts")
	lines = append(lines, "#EXTINF:2.866667,", "ad_3.ts")
	lines = append(lines, "#EXTINF:2.966667,", "ad_4.ts")
	lines = append(lines, "#EXT-X-DISCONTINUITY")
	for i := 0; i < 30; i++ {
		lines = append(lines, "#EXTINF:3.920,", fmt.Sprintf("main_1_%d.ts", i))
	}
	lines = append(lines, "#EXT-X-ENDLIST")

	out := filterAdsFromM3U8WithProbe(context.Background(), strings.Join(lines, "\n"), srv.URL+"/2000k/hls/mixed.m3u8", false)
	for i := 0; i < 5; i++ {
		if strings.Contains(out, fmt.Sprintf("ad_%d.ts", i)) {
			t.Fatalf("expected ad_%d.ts stripped via 25fps fallback even when probe fails", i)
		}
	}
	if !strings.Contains(out, "main_0_0.ts") || !strings.Contains(out, "main_1_29.ts") {
		t.Fatalf("expected main segments preserved")
	}
}
