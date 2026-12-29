package stt

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
)

// The recognition servers take 16 kHz mono PCM in files of up to 8 MiB, and
// the length of a transcript is capped: past 30 seconds of audio the cap no
// longer grows, and a longer recording comes back cut off. Asterisk records
// 8 kHz, up to seven minutes a turn, so every recording is converted here and a
// long one is cut into parts. ffmpeg could do the conversion, but the cuts need
// the samples anyway.
const (
	uploadRate = 16000
	// maxPartSeconds is the longest part sent in one request, 0.9 MB.
	maxPartSeconds = 30
	// minPartSeconds keeps the last part from being a scrap of a word: the
	// model recognises a second of speech out of context badly.
	minPartSeconds = 5
)

// readRecording reads a mono 16-bit PCM WAV. The data size of an interrupted
// recording may promise more than the file holds; what is there counts.
func readRecording(path string) (pcm []int16, rate int, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("open audio: %w", err)
	}
	if len(raw) < 12 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, 0, errors.New("the recording is not a WAV file")
	}
	for rest := raw[12:]; len(rest) >= 8; {
		id, size := string(rest[:4]), int64(binary.LittleEndian.Uint32(rest[4:]))
		rest = rest[8:]
		if size > int64(len(rest)) {
			size = int64(len(rest))
		}
		chunk := rest[:size]
		switch id {
		case "fmt ":
			if len(chunk) < 16 {
				return nil, 0, errors.New("the recording's WAV header is cut short")
			}
			format, channels, bits := binary.LittleEndian.Uint16(chunk), binary.LittleEndian.Uint16(chunk[2:]), binary.LittleEndian.Uint16(chunk[14:])
			if format != 1 || channels != 1 || bits != 16 {
				return nil, 0, fmt.Errorf("unsupported recording: format %d, %d channels, %d bits", format, channels, bits)
			}
			rate = int(binary.LittleEndian.Uint32(chunk[4:]))
		case "data":
			if rate == 0 {
				return nil, 0, errors.New("the recording's audio comes before its format")
			}
			if len(chunk) < 2 {
				return nil, 0, errors.New("the recording holds no audio")
			}
			pcm = make([]int16, len(chunk)/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(chunk[2*i:]))
			}
			return pcm, rate, nil
		}
		if size%2 == 1 && size < int64(len(rest)) {
			size++ // chunks are padded to an even length
		}
		rest = rest[size:]
	}
	return nil, 0, errors.New("the recording holds no audio")
}

// splitAtPauses cuts a recording into parts of at most maxPartSeconds. Every
// cut is made in the second half of the part it ends, so a long utterance gives
// few parts, and leaves at least minPartSeconds for the last one.
func splitAtPauses(pcm []int16, rate int) [][]int16 {
	var parts [][]int16
	longest := maxPartSeconds * rate
	for len(pcm) > longest {
		until := longest
		if left := len(pcm) - minPartSeconds*rate; until > left {
			until = left
		}
		cut := quietestPause(pcm, rate, longest/2, until)
		parts = append(parts, pcm[:cut])
		pcm = pcm[cut:]
	}
	return append(parts, pcm)
}

// quietestPause returns the middle of the quietest 200ms of pcm[from:until], a
// pause between words rather than the closure of a consonant. Of equally quiet
// places it takes the last.
func quietestPause(pcm []int16, rate, from, until int) int {
	const window = 10 // frames of 20ms
	frame := rate / 50
	frames := (until - from) / frame
	if frames < window {
		return (from + until) / 2
	}
	energy := make([]float64, frames)
	for f := range energy {
		for _, s := range pcm[from+f*frame : from+(f+1)*frame] {
			energy[f] += float64(s) * float64(s)
		}
	}
	best, lowest := 0, math.Inf(1)
	for f := 0; f+window <= frames; f++ {
		sum := 0.0
		for _, e := range energy[f : f+window] {
			sum += e
		}
		if sum <= lowest {
			best, lowest = f, sum
		}
	}
	return from + (best+window/2)*frame
}

// interpolationTaps is the half-band filter that puts one new sample between
// two recorded ones: a Hamming-windowed sinc over the 32 samples around the
// gap. It passes the telephone band unchanged and keeps the mirror image of it
// above 4 kHz more than 40 dB down.
var interpolationTaps = func() [32]float64 {
	var taps [32]float64
	sum := 0.0
	for i := range taps {
		x := float64(i) - 15.5 // distance from the new sample, in samples
		taps[i] = math.Sin(math.Pi*x) / (math.Pi * x) * (0.54 + 0.46*math.Cos(math.Pi*x/16))
		sum += taps[i]
	}
	for i := range taps {
		taps[i] /= sum // unity gain at DC
	}
	return taps
}()

// toUploadRate converts a part to the 16 kHz the servers take. Asterisk records
// 8 kHz, or 16 kHz on a wideband channel; nothing else is expected here.
func toUploadRate(pcm []int16, rate int) ([]int16, error) {
	switch rate {
	case uploadRate:
		return pcm, nil
	case uploadRate / 2:
	default:
		return nil, fmt.Errorf("unsupported recording: %d Hz", rate)
	}
	out := make([]int16, 2*len(pcm))
	for i, s := range pcm {
		acc := 0.0
		for k, tap := range interpolationTaps {
			if j := i + k - 15; j >= 0 && j < len(pcm) {
				acc += tap * float64(pcm[j])
			}
		}
		out[2*i] = s
		out[2*i+1] = int16(math.Round(math.Max(math.MinInt16, math.Min(math.MaxInt16, acc))))
	}
	return out, nil
}

// encodeWAV writes mono 16-bit PCM behind the canonical 44-byte header.
func encodeWAV(pcm []int16, rate int) []byte {
	size := 2 * len(pcm)
	b := make([]byte, 44+size)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+size))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1) // PCM
	binary.LittleEndian.PutUint16(b[22:], 1) // mono
	binary.LittleEndian.PutUint32(b[24:], uint32(rate))
	binary.LittleEndian.PutUint32(b[28:], uint32(2*rate))
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(size))
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(s))
	}
	return b
}
