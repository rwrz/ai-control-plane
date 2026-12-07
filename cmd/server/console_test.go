package main

import (
	"testing"

	"github.com/rwrz/ai-control-plane/internal/config"
)

// The status page answers "which providers can this relay call"; a provider
// missing from it reads as one without a key.
func TestStatusListsEveryProviderKey(t *testing.T) {
	cfg := config.Config{OpenAIKey: "k", OpenRouterKey: "k", GoogleKey: "k", DeepgramKey: "k",
		ElevenLabsKey: "k", InworldKey: "k", AnthropicKey: "k"}
	got := providerKeys(cfg)
	for _, p := range []string{"openai", "openrouter", "gemini", "deepgram", "elevenlabs", "inworld", "anthropic"} {
		if !got[p] {
			t.Errorf("%s has a key but the status page says it has none", p)
		}
	}
	if providerKeys(config.Config{})["anthropic"] {
		t.Error("no key must read as no key")
	}
}
