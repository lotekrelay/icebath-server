// Package sherpa loads sherpa-onnx at runtime for offline TTS and keyword spotting.
package sherpa

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/packages"
	"github.com/lotekrelay/icebath-server/v2/internal/speech"
	"github.com/lotekrelay/icebath-server/v2/internal/speech/native"
	speechpackages "github.com/lotekrelay/icebath-server/v2/internal/speech/packages"
	"github.com/lotekrelay/icebath-server/v2/pkg/fsx"
)

// named returns the packages host's program for the CPU library, or for the GPU library.
func named(gpu bool) string {
	if gpu {
		return speechpackages.SherpaGPU
	}
	return speechpackages.SherpaCPU
}

// download returns the pinned archives of the library for this computer, or none when there is no build for it.
func download(gpu bool) packages.Archives {
	p := speechpackages.Sherpa(gpu)
	if target := packages.CurrentTarget(); p.Missing(target) == "" {
		return p.Pin.For(target)
	}
	return nil
}

// Supported reports whether sherpa-onnx provides a library for this platform.
func Supported() bool {
	return native.Supported && len(download(false)) > 0
}

// Fetched reports whether a CPU or GPU sherpa-onnx library is already installed.
func Fetched(s *speech.Speech) bool {
	for _, gpu := range []bool{false, true} {
		if got, err := s.Packages().Installed(named(gpu), false); err == nil && got != nil {
			return true
		}
	}
	return false
}

// LibrarySize returns the download size in bytes for this platform, or 0 if unsupported.
func LibrarySize(gpu bool) int64 {
	var size int64
	for _, archive := range download(gpu) {
		size += archive.Size
	}
	return size
}

// Fetch asks the packages host to install the sherpa-onnx library without loading it, and returns its path. Choosing a local speech service
// or wake word engine is the user's request for it, so it does not ask for separate approval.
func Fetch(ctx context.Context, cfg *config.Config, s *speech.Speech, gpu bool) (string, error) {
	if len(download(gpu)) == 0 || !native.Supported {
		if gpu {
			return "", errors.New("Local speech engine has no GPU build for " + runtime.GOOS + "/" + runtime.GOARCH + ".")
		}
		return "", errors.New("Local speech engine has no build for " + runtime.GOOS + "/" + runtime.GOARCH + ".")
	}
	if got, err := s.Packages().Installed(named(gpu), false); err == nil && got != nil {
		return got.Binary, nil
	}
	return s.Packages().Provide(ctx, cfg, named(gpu))
}

func device(gpu bool) string {
	if gpu {
		return "GPU"
	}
	return "CPU"
}

// Module represents a loaded sherpa-onnx library bound to CPU or GPU.
type Module struct {
	gpu bool
	lib *native.Library
	api api
}

var loaded struct {
	sync.Mutex
	module *Module
}

// DeviceError is what Load returns when the process already runs the engine on the other device: one process loads the library
// once, for the GPU or for the CPU. Loaded is whether the running engine uses the GPU and Wanted whether the caller asked for it,
// so a caller that can work on either device loads again with Loaded.
type DeviceError struct{ Loaded, Wanted bool }

func (e *DeviceError) Error() string {
	return fmt.Sprintf("Local speech engine is already running on %s. Restart icebath to switch to %s.", device(e.Loaded), device(e.Wanted))
}

// Load downloads if needed and loads the process-wide sherpa-onnx module. It returns a *DeviceError when the module already runs
// on the other device.
func Load(ctx context.Context, cfg *config.Config, s *speech.Speech, gpu bool) (*Module, error) {
	loaded.Lock()
	defer loaded.Unlock()
	if m := loaded.module; m != nil {
		if m.gpu != gpu {
			return nil, &DeviceError{Loaded: m.gpu, Wanted: gpu}
		}
		return m, nil
	}
	path, err := Fetch(ctx, cfg, s, gpu)
	if err != nil {
		return nil, err
	}
	lib, err := native.Open(path, false)
	if err != nil {
		return nil, fmt.Errorf("Failed to load speech engine library: %w", err)
	}
	m := &Module{gpu: gpu, lib: lib}
	if err := lib.BindAll(m.api.table()); err != nil {
		return nil, fmt.Errorf("Failed to load speech engine library: %w", err)
	}
	loaded.module = m
	return m, nil
}

// api contains bound sherpa-onnx C API function pointers.
type api struct {
	createOfflineTts      func(config *cOfflineTtsConfig) uintptr
	destroyOfflineTts     func(tts uintptr)
	offlineTtsGenerate    func(tts uintptr, text *byte, config *cGenerationConfig, callback, arg uintptr) uintptr
	destroyGeneratedAudio func(audio uintptr)
	createKeywordSpotter  func(config *cKeywordSpotterConfig) uintptr
	destroyKeywordSpotter func(spotter uintptr)
	createKeywordStream   func(spotter uintptr) uintptr
	isKeywordStreamReady  func(spotter, stream uintptr) int32
	decodeKeywordStream   func(spotter, stream uintptr)
	resetKeywordStream    func(spotter, stream uintptr)
	getKeywordResult      func(spotter, stream uintptr) uintptr
	destroyKeywordResult  func(result uintptr)
	destroyOnlineStream   func(stream uintptr)
	onlineAcceptWaveform  func(stream uintptr, sampleRate int32, samples *float32, n int32)
}

func (a *api) table() map[string]any {
	return map[string]any{
		"SherpaOnnxCreateOfflineTts": &a.createOfflineTts, "SherpaOnnxDestroyOfflineTts": &a.destroyOfflineTts,
		"SherpaOnnxOfflineTtsGenerateWithConfig": &a.offlineTtsGenerate, "SherpaOnnxDestroyOfflineTtsGeneratedAudio": &a.destroyGeneratedAudio,
		"SherpaOnnxCreateKeywordSpotter": &a.createKeywordSpotter, "SherpaOnnxDestroyKeywordSpotter": &a.destroyKeywordSpotter,
		"SherpaOnnxCreateKeywordStream": &a.createKeywordStream, "SherpaOnnxIsKeywordStreamReady": &a.isKeywordStreamReady,
		"SherpaOnnxDecodeKeywordStream": &a.decodeKeywordStream, "SherpaOnnxResetKeywordStream": &a.resetKeywordStream,
		"SherpaOnnxGetKeywordResult": &a.getKeywordResult, "SherpaOnnxDestroyKeywordResult": &a.destroyKeywordResult,
		"SherpaOnnxDestroyOnlineStream": &a.destroyOnlineStream, "SherpaOnnxOnlineStreamAcceptWaveform": &a.onlineAcceptWaveform,
	}
}

func (m *Module) provider() string {
	if m.gpu {
		return "cuda"
	}
	return "cpu"
}

func requireFiles(paths ...string) error {
	for _, path := range paths {
		if !fsx.IsFile(path) {
			return fmt.Errorf("Missing speech model file: %s.", path)
		}
	}
	return nil
}

// VoiceType is the model_type metadata value required for VITS offline voices.
const VoiceType = "vits"

// VoiceOptions configures model files and synthesis parameters for an offline voice.
type VoiceOptions struct {
	Model       string
	Tokens      string
	DataDir     string
	NoiseScale  float32
	NoiseScaleW float32
	LengthScale float32
	Threads     int
}

// Voice represents a loaded offline TTS voice.
type Voice struct {
	api    *api
	mu     sync.Mutex
	handle uintptr
}

// NewVoice loads a VITS offline voice after validating its model_type metadata.
func (m *Module) NewVoice(o VoiceOptions) (*Voice, error) {
	if err := requireFiles(o.Model, o.Tokens); err != nil {
		return nil, err
	}
	stated, err := ReadModel(o.Model)
	if err != nil {
		return nil, err
	}
	if kind := strings.TrimSpace(stated.Metadata["model_type"]); kind != "" && !strings.EqualFold(kind, VoiceType) {
		return nil, fmt.Errorf("Voice model %s has model_type %q; only %s is supported.", o.Model, kind, VoiceType)
	}
	var held [][]byte
	config := &cOfflineTtsConfig{maxNumSentences: 1, silenceScale: 0.2}
	config.model.numThreads = int32(max(o.Threads, 1))
	config.model.provider = native.Chars(&held, m.provider())
	config.model.vits = cOfflineTtsVitsModelConfig{model: native.Chars(&held, o.Model), tokens: native.Chars(&held, o.Tokens),
		dataDir: native.Chars(&held, o.DataDir), noiseScale: o.NoiseScale, noiseScaleW: o.NoiseScaleW, lengthScale: o.LengthScale}
	handle := m.api.createOfflineTts(config)
	runtime.KeepAlive(held)
	if handle == 0 {
		return nil, fmt.Errorf("Speech engine rejected voice model %s.", o.Model)
	}
	return &Voice{api: &m.api, handle: handle}, nil
}

// Speak synthesizes text into mono float32 samples and returns the sample rate.
func (v *Voice) Speak(text string, speaker int, speed float32) ([]float32, int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.handle == 0 {
		return nil, 0, errors.New("voice is closed")
	}
	var held [][]byte
	config := &cGenerationConfig{silenceScale: 0.2, speed: speed, sid: int32(speaker)}
	audio := v.api.offlineTtsGenerate(v.handle, native.Chars(&held, text), config, 0, 0)
	runtime.KeepAlive(held)
	if audio == 0 {
		return nil, 0, errors.New("speech engine produced no audio")
	}
	defer v.api.destroyGeneratedAudio(audio)
	generated := native.At[cGeneratedAudio](audio)
	return native.Floats(generated.samples, generated.n), int(generated.sampleRate), nil
}

func (v *Voice) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.handle != 0 {
		v.api.destroyOfflineTts(v.handle)
		v.handle = 0
	}
}

// SpotterOptions configures model files and thresholds for streaming keyword spotting.
type SpotterOptions struct {
	Tokens, Encoder, Decoder, Joiner, KeywordsFile string
	Threshold                                      float64
	Threads                                        int
}

// Spotter detects keywords using a streaming transducer model.
type Spotter struct {
	mu     sync.Mutex
	api    *api
	handle uintptr
}

// NewSpotter creates a keyword spotter, reading feature dimension and sample rate from encoder metadata.
func (m *Module) NewSpotter(o SpotterOptions) (*Spotter, error) {
	if err := requireFiles(o.Tokens, o.Encoder, o.Decoder, o.Joiner); err != nil {
		return nil, err
	}
	encoder, err := ReadModel(o.Encoder)
	if err != nil {
		return nil, err
	}
	features := cFeatureConfig{}
	if len(encoder.Inputs) > 0 {
		features.featureDim = int32(encoder.Inputs[0].Last())
	}
	if rate, err := strconv.Atoi(strings.TrimSpace(encoder.Metadata["sample_rate"])); err == nil && rate > 0 {
		features.sampleRate = int32(rate)
	}
	if o.Threads <= 0 {
		return nil, fmt.Errorf("Keyword spotter requires at least 1 thread, got %d.", o.Threads)
	}
	// Non-zero threshold is required because the C API substitutes its own default for 0.
	if o.Threshold == 0 {
		return nil, errors.New("keyword threshold cannot be 0 because the C API substitutes its own default")
	}
	var held [][]byte
	config := &cKeywordSpotterConfig{
		featConfig: features,
		modelConfig: cOnlineModelConfig{transducerEncoder: native.Chars(&held, o.Encoder), transducerDecoder: native.Chars(&held, o.Decoder),
			transducerJoiner: native.Chars(&held, o.Joiner), tokens: native.Chars(&held, o.Tokens), numThreads: int32(o.Threads),
			provider: native.Chars(&held, "cpu")},
		keywordsThreshold: float32(o.Threshold), keywordsFile: native.Chars(&held, o.KeywordsFile),
	}
	handle := m.api.createKeywordSpotter(config)
	runtime.KeepAlive(held)
	if handle == 0 {
		return nil, errors.New("speech engine rejected keyword spotter settings")
	}
	return &Spotter{api: &m.api, handle: handle}, nil
}

func (k *Spotter) Close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.handle != 0 {
		k.api.destroyKeywordSpotter(k.handle)
		k.handle = 0
	}
}

// Stream is a spotter's decoding stream.
type Stream struct {
	mu     sync.Mutex
	api    *api
	handle uintptr
}

func (k *Spotter) Stream() *Stream {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.handle == 0 {
		return &Stream{api: k.api}
	}
	return &Stream{api: k.api, handle: k.api.createKeywordStream(k.handle)}
}

func (s *Stream) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle != 0 {
		s.api.destroyOnlineStream(s.handle)
		s.handle = 0
	}
}

// Accept feeds normalized float32 samples at rate into the decoding stream.
func (s *Stream) Accept(rate int, samples []float32) {
	if len(samples) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return
	}
	s.api.onlineAcceptWaveform(s.handle, int32(rate), &samples[0], int32(len(samples)))
	runtime.KeepAlive(samples)
}

func (k *Spotter) Ready(s *Stream) bool {
	if s == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return false
	}
	return k.api.isKeywordStreamReady(k.handle, s.handle) != 0
}

func (k *Spotter) Decode(s *Stream) {
	if s == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return
	}
	k.api.decodeKeywordStream(k.handle, s.handle)
}

func (k *Spotter) Reset(s *Stream) {
	if s == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return
	}
	k.api.resetKeywordStream(k.handle, s.handle)
}

// Keyword returns the detected keyword, or empty if none was detected.
func (k *Spotter) Keyword(s *Stream) string {
	if s == nil {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return ""
	}
	result := k.api.getKeywordResult(k.handle, s.handle)
	if result == 0 {
		return ""
	}
	defer k.api.destroyKeywordResult(result)
	return strings.TrimSpace(native.GoString(native.At[cKeywordResult](result).keyword))
}
