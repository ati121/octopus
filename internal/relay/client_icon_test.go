package relay

import "testing"

func TestClientIconForUserAgent(t *testing.T) {
	tests := []struct {
		userAgent string
		want      string
	}{
		{"claude-cli/2.1.0 (external, cli)", "claude"},
		{"Claude-Code/2.1.0", "claude"},
		{"codex_cli_rs/0.40.0 (Mac OS 26.0; arm64)", "codex"},
		{"acp-extension-codex/1.0", "codex"},
		{"GeminiCLI/0.9.0 (darwin; arm64)", "gemini-cli"},
		{"QwenCode/0.12.0", "qwen-code"},
		{"qwenpaw/1.0", "qwenpaw"},
		{"KimiCLI/1.4.0", "kimi"},
		{"kimi-code-cli/2.4.1", "kimi"},
		{"kimi-code-desktop/1.2.1", "kimi-code-desktop"},
		{"hermes-agent/0.8.0", "hermes"},
		{"Hindsight/1.0", "hindsight"},
		{"hindsight-agent/1.0", "hindsight"},
		{"OpenViking/0.2.0", "openviking"},
		{"openclaw/1.0", "openclaw"},
		{"opencode/1.2.3", "opencode"},
		{"cline ai-sdk/openai-compatible/3.0.37", "cline"},
		{"githubcopilotchat/0.30.0", "vscode"},
		{"github-copilot/1.0", "copilot"},
		{"github-app/1.6.2", "copilot-app"},
		{"factory-cli/1.0", "droid"},
		{"pi/1.0", "pi"},
		{"pi-desktop/1.0", "pi-desktop"},
		{"oh-my-pi/1.0", "omp"},
		{"MiniMaxCode/0.6.8", "minimax-code"},
		{"grok-pager/0.2.1", "grok"},
		{"Vibecoding Client/1.3.104 (darwin; arm64; go1.26.2)", "mothx"},
		{"ZooCode/3.90.0", "zoo-code"},
		{"HanaAgent/1.0", "hanako"},
		{"open-code-review/1.13.10 | claude", "open-code-review"},
		{"mistral-vibe/1.0", "vibe"},
		{"vibe/1.0", "vibe"},
		{"avibe/1.0", "avibe"},
		{"curl/8.4.0", "curl"},
		{"OpenAI/Python 1.10.0 hermes-agent/0.8.0", "hermes"},
		{"node/24.0 OpenViking/0.2.0", "openviking"},
		{"google-genai-sdk/2.32.0 gl-node/v25.8.2, deepseek-harness/0.2.2-rc.5 (+https://example.com)", "dsh"},
		{"Mozilla/5.0 (X11; Linux x86_64) OpenCode/1.2.3", "opencode"},
		{"  python-httpx/0.28.1\tHindsight/1.0  ", "hindsight"},
		{"node/24 (comment (hermes-agent/1.0)) QwenCode/0.12.0", "qwen-code"},
		{"", "generic"},
		{"   ", "generic"},
		{"node", "generic"},
		{"node/24.0", "generic"},
		{"Bun/1.2.3", "generic"},
		{"python-httpx/0.28.1", "generic"},
		{"OpenAI/JS 4.0", "generic"},
		{"Mozilla/5.0 (compatible; hermes-agent/1.0)", "generic"},
		{"node/24 (comment (hermes-agent/1.0))", "generic"},
		{"node/24 (unclosed comment claude-cli/1.0", "generic"},
		{"my-custom-app/1.0 claude-cli/2.1.0", "generic"},
		{"bubble/1.0", "generic"},
		{"oink/2.0", "generic"},
		{"amplify/1.0", "generic"},
		{"cursor-other/1.0", "generic"},
		{"codexify/1.0", "generic"},
		{"hermesian/1.0", "generic"},
	}
	for _, test := range tests {
		t.Run(test.userAgent, func(t *testing.T) {
			if got := clientIconForUserAgent(test.userAgent); got != test.want {
				t.Errorf("clientIconForUserAgent(%q) = %q, want %q", test.userAgent, got, test.want)
			}
		})
	}
}
