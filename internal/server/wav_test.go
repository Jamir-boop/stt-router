package server

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func wavChunk(id string, body []byte) []byte {
	b := append([]byte(id), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(body)))
	b = append(b, body...)
	if len(body)%2 == 1 {
		b = append(b, 0) // pad byte
	}
	return b
}

func wavFmt(tag, channels, rate, bits int) []byte {
	f := make([]byte, 16)
	binary.LittleEndian.PutUint16(f, uint16(tag))
	binary.LittleEndian.PutUint16(f[2:], uint16(channels))
	binary.LittleEndian.PutUint32(f[4:], uint32(rate))
	binary.LittleEndian.PutUint32(f[8:], uint32(rate*channels*bits/8))
	binary.LittleEndian.PutUint16(f[12:], uint16(channels*bits/8))
	binary.LittleEndian.PutUint16(f[14:], uint16(bits))
	return wavChunk("fmt ", f)
}

func riff(chunks ...[]byte) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WAVE")
	for _, c := range chunks {
		b = append(b, c...)
	}
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

func TestParseWAV(t *testing.T) {
	pcm := pcmTone(16000, 440, 100, 0.5) // 3200 bytes
	good := wavPCM(pcm, 16000)
	oddOrder := riff(wavChunk("LIST", []byte("odd")), wavChunk("data", pcm), wavFmt(1, 2, 48000, 16))
	pastEnd := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(pastEnd[40:], 0xFFFFFFFF) // a recorder that was killed
	cases := []struct {
		name string
		file []byte
		ok   bool
		want wavInfo
	}{
		{"good", good, true, wavInfo{rate: 16000, channels: 1, dataOff: 44, dataLen: 3200}},
		{"odd chunk order, odd-sized chunk", oddOrder, true, wavInfo{rate: 48000, channels: 2, dataOff: 12 + 12 + 8, dataLen: 3200}},
		{"data size past the end", pastEnd, true, wavInfo{rate: 16000, channels: 1, dataOff: 44, dataLen: 3200}},
		{"float", riff(wavFmt(3, 1, 16000, 32), wavChunk("data", pcm)), false, wavInfo{}},
		{"8-bit", riff(wavFmt(1, 1, 16000, 8), wavChunk("data", pcm)), false, wavInfo{}},
		{"5 channels", riff(wavFmt(1, 5, 16000, 16), wavChunk("data", pcm)), false, wavInfo{}},
		{"no data chunk", riff(wavFmt(1, 1, 16000, 16)), false, wavInfo{}},
		{"truncated header", good[:30], false, wavInfo{}},
		{"not a WAV", append([]byte("OggS\x00\x02\x00\x00"), pcm...), false, wavInfo{}},
	}
	for _, c := range cases {
		got, ok := parseWAV(bytes.NewReader(c.file), int64(len(c.file)))
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestCutPointsLandInSilence(t *testing.T) {
	file := toneWAV(3 << 20) // 20 s tone, 1 s silence, repeated
	w, ok := parseWAV(bytes.NewReader(file), int64(len(file)))
	if !ok {
		t.Fatal("not parsed")
	}
	const limit = 1 << 20
	cuts, err := cutPoints(bytes.NewReader(file), w, limit)
	if err != nil || len(cuts) < 4 || cuts[0] != 0 || cuts[len(cuts)-1] != w.dataLen {
		t.Fatalf("cuts %v err %v", cuts, err)
	}
	period := 21 * w.byteRate()
	for i := 1; i < len(cuts); i++ {
		if size := wavHeaderSize + cuts[i] - cuts[i-1]; size > limit || cuts[i]%w.blockAlign() != 0 {
			t.Errorf("part %d: %d bytes, cut %d", i, size, cuts[i])
		}
		if i < len(cuts)-1 && cuts[i]%period < 20*w.byteRate() {
			t.Errorf("cut %d at %.2f s is in the tone", i, w.seconds(cuts[i]))
		}
	}
}

func TestCutPointsTenMinutes(t *testing.T) {
	file := wavPCM(pcmSilence(800, 25*60*1000), 800) // 25 min, small, so no size limit applies
	w, _ := parseWAV(bytes.NewReader(file), int64(len(file)))
	cuts, err := cutPoints(bytes.NewReader(file), w, 1<<30)
	if err != nil || len(cuts) != 4 {
		t.Fatalf("cuts %v err %v", cuts, err)
	}
	for i := 1; i < len(cuts)-1; i++ {
		if d := w.seconds(cuts[i] - cuts[i-1]); d > 600 || d < 570 {
			t.Errorf("part %d is %.1f s", i, d)
		}
	}
}

func TestHasSpeech(t *testing.T) {
	w := wavInfo{rate: 16000, channels: 1}
	click := append(pcmSilence(16000, 1000), append(pcmTone(16000, 440, 40, 0.5), pcmSilence(16000, 1000)...)...)
	for name, c := range map[string]struct {
		pcm  []byte
		want bool
	}{
		"tone":    {append(pcmSilence(16000, 2000), pcmTone(16000, 440, 500, 0.3)...), true},
		"silence": {pcmSilence(16000, 3000), false},
		"click":   {click, false},
	} {
		if got, err := hasSpeech(bytes.NewReader(c.pcm), w); got != c.want || err != nil {
			t.Errorf("%s: %v %v, want %v", name, got, err, c.want)
		}
	}
}

func TestParseWAVChunkLimit(t *testing.T) {
	chunks := [][]byte{wavFmt(1, 1, 16000, 16)}
	for range wavMaxChunks {
		chunks = append(chunks, wavChunk("junk", nil))
	}
	file := riff(append(chunks, wavChunk("data", make([]byte, 100)))...)
	if _, ok := parseWAV(bytes.NewReader(file), int64(len(file))); ok {
		t.Error("a WAV with too many chunks must not be split")
	}
}
