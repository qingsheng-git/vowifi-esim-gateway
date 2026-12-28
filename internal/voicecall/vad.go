package voicecall

import (
	"time"

	"esim-smsd/internal/voiceai"
)

const (
	defaultVADSpeechRMS          = 380.0
	defaultVADSilenceDuration    = 900 * time.Millisecond
	defaultVADMinSpeechFrames    = 8    // 160 ms
	defaultVADPreRollFrames      = 15   // 300 ms
	defaultVADMaxUtteranceFrames = 1000 // 20 s
	trailingSilenceKeepFrames    = 10   // keep up to 200 ms tail for clean ASR endings
)

// VADConfig tunes energy-based utterance segmentation over 20 ms 16 kHz PCM frames.
type VADConfig struct {
	SpeechRMS          float64
	SilenceDuration    time.Duration
	MinSpeechFrames    int
	PreRollFrames      int
	MaxUtteranceFrames int
}

// Segmenter buffers 20 ms 16 kHz frames and emits complete spoken utterances once
// trailing silence exceeds SilenceDuration (or MaxUtteranceFrames is reached).
type Segmenter struct {
	speechRMS          float64
	silenceLimitFrames int
	minSpeechFrames    int
	preRollFrames      int
	maxUtteranceFrames int

	noiseFloor    float64
	inSpeech      bool
	speechFrames  int
	silenceFrames int
	totalFrames   int
	preRoll       [][]int16
	utterance     []int16
}

// NewSegmenter creates a Segmenter with sensible defaults for any unset fields.
func NewSegmenter(cfg VADConfig) *Segmenter {
	if cfg.SpeechRMS <= 0 {
		cfg.SpeechRMS = defaultVADSpeechRMS
	}
	if cfg.SilenceDuration <= 0 {
		cfg.SilenceDuration = defaultVADSilenceDuration
	}
	silenceFrames := int(cfg.SilenceDuration / (FrameDurationMs * time.Millisecond))
	if silenceFrames <= 0 {
		silenceFrames = 1
	}
	if cfg.MinSpeechFrames <= 0 {
		cfg.MinSpeechFrames = defaultVADMinSpeechFrames
	}
	if cfg.PreRollFrames <= 0 {
		cfg.PreRollFrames = defaultVADPreRollFrames
	}
	if cfg.MaxUtteranceFrames <= 0 {
		cfg.MaxUtteranceFrames = defaultVADMaxUtteranceFrames
	}
	return &Segmenter{
		speechRMS:          cfg.SpeechRMS,
		silenceLimitFrames: silenceFrames,
		minSpeechFrames:    cfg.MinSpeechFrames,
		preRollFrames:      cfg.PreRollFrames,
		maxUtteranceFrames: cfg.MaxUtteranceFrames,
		preRoll:            make([][]int16, 0, cfg.PreRollFrames),
	}
}

// InSpeech reports whether the segmenter is currently inside an active utterance.
func (s *Segmenter) InSpeech() bool {
	return s.inSpeech
}

// Reset clears active utterance and pre-roll buffers (e.g., after AI TTS playback and echo guard).
func (s *Segmenter) Reset() {
	s.inSpeech = false
	s.speechFrames = 0
	s.silenceFrames = 0
	s.totalFrames = 0
	s.preRoll = s.preRoll[:0]
	s.utterance = nil
}

// PushFrame ingests one 20 ms 16 kHz PCM frame (typically 320 samples) and returns
// a complete utterance once end-of-speech or max-utterance cap is reached.
func (s *Segmenter) PushFrame(frame []int16) ([]int16, bool) {
	if len(frame) == 0 {
		return nil, false
	}

	rms := voiceai.RMS(frame)
	threshold := s.effectiveThreshold()
	isSpeech := rms >= threshold

	if !s.inSpeech {
		if isSpeech {
			s.inSpeech = true
			s.speechFrames = 1
			s.silenceFrames = 0
			s.totalFrames = 1
			capHint := (len(s.preRoll) + 1) * len(frame)
			s.utterance = make([]int16, 0, capHint)
			for _, pre := range s.preRoll {
				s.utterance = append(s.utterance, pre...)
			}
			s.preRoll = s.preRoll[:0]
			s.utterance = append(s.utterance, frame...)
			if s.totalFrames >= s.maxUtteranceFrames {
				return s.flushUtterance()
			}
			return nil, false
		}

		s.updateNoiseFloor(rms)
		s.pushPreRoll(frame)
		return nil, false
	}

	// Currently inside an utterance.
	s.utterance = append(s.utterance, frame...)
	s.totalFrames++
	if isSpeech {
		s.speechFrames++
		s.silenceFrames = 0
	} else {
		s.silenceFrames++
	}

	if s.totalFrames >= s.maxUtteranceFrames {
		return s.flushUtterance()
	}

	if s.silenceFrames >= s.silenceLimitFrames {
		// Trim long trailing silence down to a modest tail so ASR keeps clean word endings
		// without processing nearly a full second of dead air.
		trimFrames := s.silenceFrames - trailingSilenceKeepFrames
		if trimFrames > 0 {
			trimSamples := trimFrames * len(frame)
			if trimSamples < len(s.utterance) {
				s.utterance = s.utterance[:len(s.utterance)-trimSamples]
			}
		}
		return s.flushUtterance()
	}

	return nil, false
}

func (s *Segmenter) effectiveThreshold() float64 {
	// Adaptive floor raises threshold gently above steady line hum while clamping so
	// normal telephone speech is never drowned out.
	adaptive := s.noiseFloor * 1.8
	maxAdaptive := s.speechRMS * 1.8
	if adaptive > maxAdaptive {
		adaptive = maxAdaptive
	}
	if adaptive > s.speechRMS {
		return adaptive
	}
	return s.speechRMS
}

func (s *Segmenter) updateNoiseFloor(rms float64) {
	const alpha = 0.05
	clamped := rms
	if clamped > s.speechRMS {
		clamped = s.speechRMS
	}
	if s.noiseFloor == 0 {
		s.noiseFloor = clamped * alpha
		return
	}
	s.noiseFloor = s.noiseFloor*(1-alpha) + clamped*alpha
}

func (s *Segmenter) pushPreRoll(frame []int16) {
	cloned := append([]int16(nil), frame...)
	if len(s.preRoll) < s.preRollFrames {
		s.preRoll = append(s.preRoll, cloned)
		return
	}
	copy(s.preRoll, s.preRoll[1:])
	s.preRoll[len(s.preRoll)-1] = cloned
}

func (s *Segmenter) flushUtterance() ([]int16, bool) {
	if s.speechFrames < s.minSpeechFrames {
		s.Reset()
		return nil, false
	}
	out := s.utterance
	s.Reset()
	return out, true
}
