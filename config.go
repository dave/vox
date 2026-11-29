package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type Provider struct {
	Type    string `yaml:"type"` // "groq" or "deepgram"
	Model   string `yaml:"model"`
	Timeout int    `yaml:"timeout_seconds"`
}

type Replacement struct {
	From          string `yaml:"from"`
	To            string `yaml:"to"`
	CaseSensitive bool   `yaml:"case_sensitive"`
}

type Config struct {
	Language         string        `yaml:"language"`
	MinHoldMs        int           `yaml:"min_hold_ms"`
	DoubleTapMs      int           `yaml:"double_tap_ms"`
	TailMs           int           `yaml:"tail_ms"`
	WarnSeconds      int           `yaml:"warn_seconds"`
	MaxSeconds       int           `yaml:"max_seconds"`
	RestoreClipboard bool          `yaml:"restore_clipboard"`
	Insert           string        `yaml:"insert"`         // "type" (default) or "paste"
	PasteApps        []string      `yaml:"paste_apps"`     // apps that always get paste
	TypeChunk        int           `yaml:"type_chunk"`     // characters per synthetic key event (1-16)
	TypeDelayMs      int           `yaml:"type_delay_ms"`  // gap between key events
	SlowTypeApps     []string      `yaml:"slow_type_apps"` // apps that get 1 char per event, slow_type_delay_ms apart
	SlowTypeDelayMs  int           `yaml:"slow_type_delay_ms"`
	HedgeMs          int           `yaml:"hedge_ms"`    // start the next provider if no answer after this long (0 = only on failure)
	HerdrPaste       bool          `yaml:"herdr_paste"` // in Herdr, paste via `herdr-app do terminal.paste`
	StartSound       string        `yaml:"start_sound"`
	StopSound        string        `yaml:"stop_sound"`
	WarnSound        string        `yaml:"warn_sound"`
	ErrorSound       string        `yaml:"error_sound"`
	SuccessSound     string        `yaml:"success_sound"`
	FallbackSound    string        `yaml:"fallback_sound"`
	StartVolume      float64       `yaml:"start_volume"`
	StopVolume       float64       `yaml:"stop_volume"`
	WarnVolume       float64       `yaml:"warn_volume"`
	ErrorVolume      float64       `yaml:"error_volume"`
	SuccessVolume    float64       `yaml:"success_volume"`
	FallbackVolume   float64       `yaml:"fallback_volume"`
	TickSound        string        `yaml:"tick_sound"`
	TickVolume       float64       `yaml:"tick_volume"`
	TickMs           int           `yaml:"tick_ms"`
	PromptMaxChars   int           `yaml:"prompt_max_chars"`
	SpeechRMS        float64       `yaml:"speech_rms"`
	MinSpeechMs      int           `yaml:"min_speech_ms"`
	NoSpeechProb     float64       `yaml:"no_speech_prob"`
	Providers        []Provider    `yaml:"providers"`
	Terms            []string      `yaml:"terms"`
	Replacements     []Replacement `yaml:"replacements"`
}

func configPath() string {
	if p := os.Getenv("VOX_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "vox", "config.yaml")
}

func defaults() Config {
	return Config{
		Language:         "en",
		MinHoldMs:        250,
		DoubleTapMs:      400,
		TailMs:           250,
		WarnSeconds:      25,
		MaxSeconds:       30,
		RestoreClipboard: false,
		Insert:           "type",
		TypeChunk:        16,
		TypeDelayMs:      3,
		SlowTypeDelayMs:  5,
		HerdrPaste:       true,
		HedgeMs:          1000,
		StartSound:       "/System/Library/Sounds/Tink.aiff",
		StopSound:        "/System/Library/Sounds/Pop.aiff",
		WarnSound:        "/System/Library/Sounds/Funk.aiff",
		ErrorSound:       "/System/Library/Sounds/Basso.aiff",
		FallbackSound:    "/System/Library/Sounds/Purr.aiff",
		StartVolume:      1,
		StopVolume:       1,
		WarnVolume:       1,
		ErrorVolume:      1,
		SuccessVolume:    1,
		FallbackVolume:   1,
		TickSound:        "builtin",
		TickVolume:       0.25,
		TickMs:           200,
		PromptMaxChars:   800,
		SpeechRMS:        400,
		MinSpeechMs:      200,
		NoSpeechProb:     0.6,
		Providers: []Provider{
			{Type: "groq", Model: "whisper-large-v3", Timeout: 5},
			{Type: "groq", Model: "whisper-large-v3-turbo", Timeout: 5},
			{Type: "deepgram", Model: "nova-3", Timeout: 15},
		},
	}
}

var lastGood *Config

// loadConfig re-reads the file every call. On error it logs and keeps the last good config.
func loadConfig() Config {
	c := defaults()
	data, err := os.ReadFile(configPath())
	if err == nil {
		err = yaml.Unmarshal(data, &c)
	}
	if err != nil {
		if os.IsNotExist(err) {
			return c
		}
		logf("config error (using previous): %v", err)
		playSound(c.ErrorSound, c.ErrorVolume)
		if lastGood != nil {
			return *lastGood
		}
		return defaults()
	}
	lastGood = &c
	return c
}

// prompt joins terms into a Whisper prompt, truncated to PromptMaxChars.
func (c Config) prompt() string {
	var b strings.Builder
	for _, t := range c.Terms {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		sep := ""
		if b.Len() > 0 {
			sep = ", "
		}
		if b.Len()+len(sep)+len(t) > c.PromptMaxChars {
			logf("warning: dictionary truncated at %q (prompt_max_chars=%d)", t, c.PromptMaxChars)
			break
		}
		b.WriteString(sep + t)
	}
	return b.String()
}

// applyReplacements does whole-word replacement (case-insensitive unless case_sensitive).
func (c Config) applyReplacements(s string) string {
	for _, r := range c.Replacements {
		if r.From == "" {
			continue
		}
		pat := `\b` + regexp.QuoteMeta(r.From) + `\b`
		if !r.CaseSensitive {
			pat = "(?i)" + pat
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			logf("bad replacement %q: %v", r.From, err)
			continue
		}
		if re.MatchString(s) {
			logf("replaced %q → %q", r.From, r.To)
			s = re.ReplaceAllLiteralString(s, r.To)
		}
	}
	return s
}

// silent reports whether pcm has too little speech-level audio to transcribe.
func (c Config) silent(pcm []byte) bool {
	ms, maxRMS := speechMs(pcm, c.SpeechRMS)
	logf("level: %dms above speech_rms %.0f (loudest frame %d)", ms, c.SpeechRMS, maxRMS)
	return ms < c.MinSpeechMs
}

// shouldType reports whether text for the frontmost app should be typed
// as keystrokes rather than pasted via the clipboard.
func (c Config) shouldType(app string) bool {
	for _, a := range c.PasteApps {
		if strings.EqualFold(a, app) {
			return false
		}
	}
	return c.Insert != "paste"
}

// typeRate returns chunk size and delay for typing into app.
func (c Config) typeRate(app string) (chunk, delayMs int) {
	for _, a := range c.SlowTypeApps {
		if strings.EqualFold(a, app) {
			return 1, c.SlowTypeDelayMs
		}
	}
	return c.TypeChunk, c.TypeDelayMs
}

func (c Config) String() string {
	return fmt.Sprintf("%d providers, %d terms, %d replacements", len(c.Providers), len(c.Terms), len(c.Replacements))
}
