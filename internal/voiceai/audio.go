package voiceai

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const wavHeaderSize = 44

// ResamplePCM converts mono 16-bit PCM from inRate Hz to outRate Hz using
// linear interpolation. When downsampling, a zero-phase triangular anti-alias
// smoothing pass is applied first to reduce high-frequency aliasing.
func ResamplePCM(in []int16, inRate, outRate int) []int16 {
	if len(in) == 0 || inRate <= 0 || outRate <= 0 {
		return nil
	}
	if inRate == outRate {
		out := make([]int16, len(in))
		copy(out, in)
		return out
	}

	src := make([]float64, len(in))
	for i, s := range in {
		src[i] = float64(s)
	}

	// Apply triangular 3-tap [0.25, 0.5, 0.25] anti-alias smoothing when downsampling.
	// For >2x downsampling (e.g. 24kHz -> 8kHz), run a second pass ([1,4,6,4,1]/16).
	if outRate < inRate && len(src) >= 3 {
		passes := 1
		if inRate > outRate*2 {
			passes = 2
		}
		tmp := make([]float64, len(src))
		for range passes {
			tmp[0] = 0.75*src[0] + 0.25*src[1]
			for i := 1; i < len(src)-1; i++ {
				tmp[i] = 0.25*src[i-1] + 0.5*src[i] + 0.25*src[i+1]
			}
			last := len(src) - 1
			tmp[last] = 0.25*src[last-1] + 0.75*src[last]
			src, tmp = tmp, src
		}
	}

	outLen := int(math.Round(float64(len(in)) * float64(outRate) / float64(inRate)))
	if outLen < 1 {
		outLen = 1
	}

	out := make([]int16, outLen)
	ratio := float64(inRate) / float64(outRate)
	lastIdx := len(src) - 1
	for i := range outLen {
		pos := float64(i) * ratio
		idx0 := int(pos)
		if idx0 >= lastIdx {
			out[i] = clampInt16(src[lastIdx])
			continue
		}
		frac := pos - float64(idx0)
		val := src[idx0]*(1.0-frac) + src[idx0+1]*frac
		out[i] = clampInt16(val)
	}
	return out
}

func clampInt16(v float64) int16 {
	r := math.Round(v)
	if r > math.MaxInt16 {
		return math.MaxInt16
	}
	if r < math.MinInt16 {
		return math.MinInt16
	}
	return int16(r)
}

// PCM16ToLEBytes encodes 16-bit signed PCM samples into little-endian bytes.
func PCM16ToLEBytes(samples []int16) []byte {
	if len(samples) == 0 {
		return nil
	}
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// LEBytesToPCM16 decodes little-endian 16-bit signed PCM bytes into samples.
// Any trailing odd byte is ignored.
func LEBytesToPCM16(raw []byte) []int16 {
	n := len(raw) / 2
	if n == 0 {
		return nil
	}
	out := make([]int16, n)
	for i := range n {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
	}
	return out
}

// RMS computes the root-mean-square amplitude of 16-bit PCM samples.
func RMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		f := float64(s)
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// GainNormalize boosts quiet audio using the 99.5th-percentile reference amplitude
// for ASR pre-processing without mutating the input slice.
func GainNormalize(samples []int16, maxGain float64, targetAmp float64) []int16 {
	if len(samples) == 0 {
		return nil
	}
	if maxGain <= 0 {
		maxGain = 16.0
	}
	if targetAmp <= 0 {
		targetAmp = 22000.0
	}

	absSub := make([]int32, 0, (len(samples)+3)/4)
	var peak int32
	for i, s := range samples {
		a := absInt32(int32(s))
		if a > peak {
			peak = a
		}
		if i%4 == 0 {
			absSub = append(absSub, a)
		}
	}

	out := make([]int16, len(samples))
	if peak == 0 {
		copy(out, samples)
		return out
	}

	var refAmp int32
	if len(absSub) > 0 {
		slices.Sort(absSub)
		idx := int(float64(len(absSub)) * 0.995)
		if idx >= len(absSub) {
			idx = len(absSub) - 1
		}
		refAmp = absSub[idx]
	} else {
		refAmp = peak
	}
	if peak/3 > refAmp {
		refAmp = peak / 3
	}
	if refAmp < 1 {
		refAmp = 1
	}

	threshold := math.Min(10000.0, targetAmp*0.85)
	if float64(refAmp) >= threshold {
		copy(out, samples)
		return out
	}

	gain := math.Min(maxGain, targetAmp/float64(refAmp))
	if gain <= 1.05 {
		copy(out, samples)
		return out
	}

	for i, s := range samples {
		v := math.Round(float64(s) * gain)
		if v > 32767 {
			v = 32767
		} else if v < -32767 {
			v = -32767
		}
		out[i] = int16(v)
	}
	return out
}

func absInt32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// TrimSilence trims leading silence (abs < 120) keeping a 40ms lead-in pad and
// trailing silence keeping an 80ms tail pad. If all samples are silent (or
// sampleRate <= 0), it returns the original slice safely.
func TrimSilence(samples []int16, sampleRate int) []int16 {
	if len(samples) == 0 || sampleRate <= 0 {
		return samples
	}
	const silenceThresh int32 = 120
	first := -1
	for i, s := range samples {
		if absInt32(int32(s)) >= silenceThresh {
			first = i
			break
		}
	}
	if first < 0 {
		return samples
	}
	last := first
	for i := len(samples) - 1; i > first; i-- {
		if absInt32(int32(samples[i])) >= silenceThresh {
			last = i
			break
		}
	}

	leadPad := sampleRate * 40 / 1000
	tailPad := sampleRate * 80 / 1000
	start := max(0, first-leadPad)
	end := min(len(samples), last+1+tailPad)
	out := make([]int16, end-start)
	copy(out, samples[start:end])
	return out
}

// EncodeWAVMono16k encodes 16kHz mono 16-bit PCM into a standard 44-byte header RIFF/WAVE payload.
func EncodeWAVMono16k(samples []int16) []byte {
	dataSize := uint32(len(samples) * 2)
	buf := make([]byte, wavHeaderSize+int(dataSize))
	writeWAVHeader(buf[:wavHeaderSize], 16000, 1, dataSize)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[wavHeaderSize+i*2:], uint16(s))
	}
	return buf
}

func writeWAVHeader(dst []byte, sampleRate int, channels uint16, dataSize uint32) {
	const bitsPerSample uint16 = 16
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := uint32(sampleRate) * uint32(blockAlign)

	copy(dst[0:4], "RIFF")
	binary.LittleEndian.PutUint32(dst[4:8], 36+dataSize)
	copy(dst[8:12], "WAVE")
	copy(dst[12:16], "fmt ")
	binary.LittleEndian.PutUint32(dst[16:20], 16)
	binary.LittleEndian.PutUint16(dst[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(dst[22:24], channels)
	binary.LittleEndian.PutUint32(dst[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(dst[28:32], byteRate)
	binary.LittleEndian.PutUint16(dst[32:34], blockAlign)
	binary.LittleEndian.PutUint16(dst[34:36], bitsPerSample)
	copy(dst[36:40], "data")
	binary.LittleEndian.PutUint32(dst[40:44], dataSize)
}

// StereoWAVRecorder writes a 2-channel 16-bit PCM WAV recording (left = caller, right = AI).
type StereoWAVRecorder struct {
	mu         sync.Mutex
	file       *os.File
	sampleRate int
	dataBytes  uint64
	closed     bool
}

// NewStereoWAVRecorder creates a new stereo WAV file (mode 0600, parent dirs 0700)
// and writes an initial 44-byte RIFF/WAVE header.
func NewStereoWAVRecorder(path string, sampleRate int) (*StereoWAVRecorder, error) {
	if sampleRate <= 0 {
		return nil, fmt.Errorf("invalid sample rate %d", sampleRate)
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating wav dir %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening wav file %s: %w", path, err)
	}
	var hdr [wavHeaderSize]byte
	writeWAVHeader(hdr[:], sampleRate, 2, 0)
	if _, err := f.Write(hdr[:]); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("writing wav header: %w", err)
	}
	return &StereoWAVRecorder{
		file:       f,
		sampleRate: sampleRate,
	}, nil
}

// WriteFrame interleaves left (caller) and right (AI) mono frames into the stereo WAV file.
// If one channel slice is shorter, it is zero-padded to match the longer slice.
func (r *StereoWAVRecorder) WriteFrame(left, right []int16) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed || r.file == nil {
		return os.ErrClosed
	}
	n := max(len(left), len(right))
	if n == 0 {
		return nil
	}
	buf := make([]byte, n*4)
	for i := range n {
		var l, rg int16
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			rg = right[i]
		}
		binary.LittleEndian.PutUint16(buf[i*4:], uint16(l))
		binary.LittleEndian.PutUint16(buf[i*4+2:], uint16(rg))
	}
	written, err := r.file.Write(buf)
	r.dataBytes += uint64(written)
	if err != nil {
		return fmt.Errorf("writing stereo wav frame: %w", err)
	}
	return nil
}

// Close finalizes the WAV RIFF and data chunk sizes and closes the underlying file.
// Calling Close multiple times is safe and idempotent.
func (r *StereoWAVRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil
	}
	r.closed = true
	if r.file == nil {
		return nil
	}

	const maxWAVData = uint64(math.MaxUint32 - 36)
	dataSize := uint32(min(r.dataBytes, maxWAVData))
	var sizeBuf [4]byte

	var firstErr error
	binary.LittleEndian.PutUint32(sizeBuf[:], 36+dataSize)
	if _, err := r.file.WriteAt(sizeBuf[:], 4); err != nil {
		firstErr = fmt.Errorf("updating wav riff size: %w", err)
	}
	binary.LittleEndian.PutUint32(sizeBuf[:], dataSize)
	if _, err := r.file.WriteAt(sizeBuf[:], 40); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("updating wav data size: %w", err)
	}
	if err := r.file.Close(); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("closing wav file: %w", err)
	}
	r.file = nil
	return firstErr
}

// extractWAVDataChunk extracts the raw PCM bytes from the "data" chunk of a RIFF/WAVE payload.
// This handles standard 44-byte WAV headers as well as WAV files with extra chunks (e.g. afconvert FLLR).
func extractWAVDataChunk(wav []byte) ([]byte, error) {
	if len(wav) < 12 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errors.New("not a valid RIFF/WAVE file")
	}
	off := 12
	for off+8 <= len(wav) {
		chunkID := string(wav[off : off+4])
		chunkSize := int(binary.LittleEndian.Uint32(wav[off+4 : off+8]))
		off += 8
		if chunkSize < 0 || off+chunkSize > len(wav) {
			if chunkID == "data" && off < len(wav) {
				return wav[off:], nil
			}
			return nil, fmt.Errorf("truncated wav chunk %q", chunkID)
		}
		if chunkID == "data" {
			return wav[off : off+chunkSize], nil
		}
		off += chunkSize
		if chunkSize%2 == 1 {
			off++ // RIFF chunks are word-aligned
		}
	}
	return nil, errors.New("wav data chunk not found")
}
