package server

// Splitting of long PCM WAV uploads into parts that fit the max_file_mb of
// the first target, cut in the quietest place near each limit.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"

	"github.com/Jamir-boop/stt-router/internal/config"
)

const (
	wavHeaderSize      = 44
	splitMarginPercent = 5   // a part is at most 95 % of the smallest max_file_mb
	splitPartSeconds   = 600 // at most 10 min per part, for more parallel parts
	splitSearchSeconds = 30  // how far back from the maximum cut point to look for silence
	splitWindowFrames  = 5   // the quietest window is 5 VAD frames (100 ms)
	wavMaxChunks       = 64  // a real WAV has a few chunks; a crafted one could have millions
)

// wavInfo is the format and data chunk of a 16-bit PCM WAV.
type wavInfo struct {
	rate, channels int
	dataOff        int64 // file offset of the first sample
	dataLen        int64 // whole sample frames only
}

func (w wavInfo) blockAlign() int64 { return int64(w.channels) * 2 }

func (w wavInfo) byteRate() int64 { return int64(w.rate) * w.blockAlign() }

func (w wavInfo) seconds(dataBytes int64) float64 { return float64(dataBytes) / float64(w.byteRate()) }

// parseWAV reads the RIFF header of a 16-bit PCM WAV, mono or stereo, with its chunks in any
// order. It reports false for any other file, which then goes upstream unchanged.
func parseWAV(r io.ReaderAt, size int64) (wavInfo, bool) {
	var w wavInfo
	head := make([]byte, 12)
	if _, err := r.ReadAt(head, 0); err != nil || string(head[:4]) != "RIFF" || string(head[8:12]) != "WAVE" {
		return w, false
	}
	haveFmt, haveData := false, false
	ch := make([]byte, 8)
	for off, i := int64(12), 0; off+8 <= size && !(haveFmt && haveData) && i < wavMaxChunks; i++ {
		if _, err := r.ReadAt(ch, off); err != nil {
			return w, false
		}
		n := int64(binary.LittleEndian.Uint32(ch[4:]))
		switch string(ch[:4]) {
		case "fmt ":
			if n < 16 {
				return w, false
			}
			f := make([]byte, 16)
			if _, err := r.ReadAt(f, off+8); err != nil {
				return w, false
			}
			tag, chans := binary.LittleEndian.Uint16(f), int(binary.LittleEndian.Uint16(f[2:]))
			rate, align, bits := int(binary.LittleEndian.Uint32(f[4:])), binary.LittleEndian.Uint16(f[12:]), binary.LittleEndian.Uint16(f[14:])
			if tag != 1 || bits != 16 || (chans != 1 && chans != 2) || rate <= 0 || int(align) != chans*2 {
				return w, false
			}
			w.rate, w.channels, haveFmt = rate, chans, true
		case "data":
			// A recorder that was not stopped cleanly leaves a data size past the end; the file wins.
			w.dataOff, w.dataLen, haveData = off+8, min(n, size-off-8), true
		}
		off += 8 + n + n&1 // chunks are padded to an even size
	}
	if !haveFmt || !haveData {
		return w, false
	}
	w.dataLen -= w.dataLen % w.blockAlign()
	return w, w.dataLen > 0
}

// wavHeader is a canonical 44-byte header for dataLen bytes of 16-bit PCM.
func wavHeader(rate, channels int, dataLen int64) []byte {
	align := channels * 2
	b := make([]byte, wavHeaderSize)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+dataLen))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1) // PCM
	binary.LittleEndian.PutUint16(b[22:], uint16(channels))
	binary.LittleEndian.PutUint32(b[24:], uint32(rate))
	binary.LittleEndian.PutUint32(b[28:], uint32(rate*align))
	binary.LittleEndian.PutUint16(b[32:], uint16(align))
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(dataLen))
	return b
}

// splitLimit is the largest part file in bytes for the model, from the smallest positive
// max_file_mb of the enabled accounts of its first target, or 0 when no account has a limit.
func splitLimit(cfg *config.Config, targets []config.Target) int64 {
	if len(targets) == 0 {
		return 0
	}
	smallest := 0
	for _, a := range cfg.Providers[targets[0].Provider].Accounts {
		if a.Enabled && a.MaxFileMB > 0 && (smallest == 0 || a.MaxFileMB < smallest) {
			smallest = a.MaxFileMB
		}
	}
	return int64(smallest) << 20 * (100 - splitMarginPercent) / 100
}

// cutPoints returns the part boundaries as data offsets, from 0 to w.dataLen, so that each
// part with its header is at most limit bytes and 10 min long. Each cut is the middle of the
// quietest 100 ms in the last 30 s before the maximum, by the VAD energy measure.
func cutPoints(r io.ReaderAt, w wavInfo, limit int64) ([]int64, error) {
	ba := w.blockAlign()
	maxData := min((limit-wavHeaderSize)/ba*ba, splitPartSeconds*w.byteRate())
	if maxData < ba {
		return []int64{0, w.dataLen}, nil
	}
	frame := int64(w.rate/50) * ba // one 20 ms VAD frame
	cuts := []int64{0}
	var buf []byte // at most 30 s of audio, for each cut in turn
	for start := int64(0); w.dataLen-start > maxData; {
		hi := start + maxData
		// Never search below half a part, so every part makes progress.
		lo := max(start+maxData/2, hi-splitSearchSeconds*w.byteRate())
		nframes := (hi - lo) / frame
		cut := hi
		if nframes >= splitWindowFrames {
			span := nframes * frame
			if int64(cap(buf)) < span {
				buf = make([]byte, span)
			}
			buf = buf[:span]
			if _, err := r.ReadAt(buf, w.dataOff+hi-span); err != nil {
				return nil, err
			}
			// rms[k] is frame k counted back from hi.
			rms := make([]float64, nframes)
			for k := range rms {
				end := span - int64(k)*frame
				rms[k] = frameRMS(buf[end-frame : end])
			}
			best, bestK, sum := math.Inf(1), 0, 0.0
			for k := range rms {
				sum += rms[k]
				if k >= splitWindowFrames {
					sum -= rms[k-splitWindowFrames]
				}
				// Strictly lower, so a tie keeps the window nearest hi and the part as long as possible.
				if k >= splitWindowFrames-1 && sum < best-1e-12 {
					best, bestK = sum, k-splitWindowFrames+1
				}
			}
			cut = hi - int64(bestK)*frame - (splitWindowFrames*frame/2)/ba*ba
		}
		cuts = append(cuts, cut)
		start = cut
	}
	return append(cuts, w.dataLen), nil
}

// hasSpeech reports whether the VAD finds the start of a turn (100 ms of speech frames) in the
// PCM of r. A part without one is not sent: Whisper invents text on silence.
func hasSpeech(r io.Reader, w wavInfo) (bool, error) {
	v := newVAD(vadConfig{rate: w.rate, threshold: 0.6})
	frame := make([]byte, int64(w.rate/50)*w.blockAlign())
	br := bufio.NewReaderSize(r, 256<<10)
	run := 0
	for {
		if _, err := io.ReadFull(br, frame); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return false, nil
			}
			return false, err
		}
		if !v.isSpeech(frame) {
			run = 0
		} else if run++; run >= vadOnsetFrames {
			return true, nil
		}
	}
}
