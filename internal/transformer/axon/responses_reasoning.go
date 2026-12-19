package axon

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/shared"
	"github.com/tidwall/gjson"
)

// AxonHub's Responses outbound emits only OpenAI-signed (gAAA*) reasoning from
// Messages. Give its native input merger plaintext items and opaque non-OpenAI
// Responses encrypted items at their original positions so content, summary
// parts, IDs and third-party encrypted_content survive without rebuilding the
// body, while still blocking cross-provider (Anthropic/Gemini) and blank seals.
func preserveResponsesReasoning(req *llm.Request, input json.RawMessage) error {
	if len(input) == 0 || !slices.ContainsFunc(req.Messages, hasUnsignedReasoning) {
		return nil
	}

	items := gjson.ParseBytes(input).Array()
	var fragments []llm.OpenAIResponsesRawFragment
	var omitted []int
	for i, item := range items {
		kind := item.Get("type").String()
		switch kind {
		case "reasoning":
			raw, handled, err := preservedReasoningItem(item)
			if err != nil {
				return err
			}
			if !handled {
				continue // The structured transformer owns OpenAI-signed items.
			}
			if len(raw) == 0 {
				omitted = append(omitted, i)
				continue
			}
			fragments = append(fragments, llm.OpenAIResponsesRawFragment{Type: kind, OriginalIndex: i, Raw: raw})
		case "message", "input_text", "":
			if item.Get("role").String() == "system" {
				omitted = append(omitted, i) // Moved into instructions.
			}
		}
	}
	hasExistingRaw := req.ProviderExtensions != nil &&
		req.ProviderExtensions.OpenAIResponses != nil &&
		req.ProviderExtensions.OpenAIResponses.Request != nil &&
		len(req.ProviderExtensions.OpenAIResponses.Request.RawInputItems) > 0
	if len(fragments) == 0 && !hasExistingRaw {
		return nil
	}

	fragments = append(fragments, interleavedToolOutputs(req, items)...)
	req.ProviderExtensions = llm.CloneProviderExtensions(req.ProviderExtensions)
	ext := llm.EnsureOpenAIResponsesProviderExtensions(req)
	if ext.Request == nil {
		ext.Request = &llm.OpenAIResponsesRequestExtensions{}
	}
	ext.Request.RawInputItems = append(ext.Request.RawInputItems, fragments...)
	ext.Request.OmittedInputItemIndices = omitted
	return nil
}

func hasUnsignedReasoning(m llm.Message) bool {
	for i := range m.ReasoningItems {
		if shared.DecodeOpenAIEncryptedContent(&m.ReasoningItems[i].Signature) == nil {
			return true
		}
	}
	return false
}

// AxonHub hoists tool results next to their calls for Chat. Only a result
// separated from its call group needs a raw slot. Leave adjacent results,
// including parallel calls in reverse result order, to the transformer.
func interleavedToolOutputs(req *llm.Request, items []gjson.Result) []llm.OpenAIResponsesRawFragment {
	var results []llm.OpenAIResponsesRawFragment
	groups := make(map[string]int)
	moved := make(map[string]bool)
	group, inCalls := -1, false
	for i, item := range items {
		kind := item.Get("type").String()
		switch kind {
		case "function_call", "custom_tool_call":
			if !inCalls {
				group = i
			}
			groups[item.Get("call_id").String()] = group
			inCalls = true
			continue
		case "function_call_output", "custom_tool_call_output":
			id := item.Get("call_id").String()
			results = append(results, llm.OpenAIResponsesRawFragment{Type: kind, CallID: id, OriginalIndex: i})
			if callGroup, ok := groups[id]; ok && id != "" && callGroup != group {
				moved[id] = true
			}
		default:
			group = -1
		}
		inCalls = false
	}
	if len(moved) == 0 {
		return nil
	}
	// A call ID can recur across turns. Replace all results for an affected
	// ID, keeping a separate original position for each occurrence.
	req.Messages = slices.DeleteFunc(slices.Clone(req.Messages), func(m llm.Message) bool {
		return m.Role == "tool" && m.ToolCallID != nil && moved[*m.ToolCallID]
	})
	results = slices.DeleteFunc(results, func(result llm.OpenAIResponsesRawFragment) bool { return !moved[result.CallID] })
	for i := range results {
		results[i].Raw = json.RawMessage(items[results[i].OriginalIndex].Raw)
	}
	return results
}

func reasoningEncryptedContent(item gjson.Result) (string, bool) {
	if field := item.Get("encrypted_content"); field.Exists() {
		return field.String(), field.Type == gjson.String
	}
	var value string
	var ok bool
	item.ForEach(func(key, field gjson.Result) bool {
		if strings.EqualFold(key.String(), "encrypted_content") {
			value = field.String()
			ok = field.Type == gjson.String
			return false
		}
		return true
	})
	return value, ok
}

func preservedReasoningItem(item gjson.Result) (json.RawMessage, bool, error) {
	if signature, ok := reasoningEncryptedContent(item); ok && strings.TrimSpace(signature) != "" {
		switch shared.GuessSignatureProvider(signature).Provider {
		case shared.ProviderOpenAI:
			return nil, false, nil
		case shared.ProviderAnthropic, shared.ProviderGemini:
			// Strip cross-provider signatures below; drop the item if no plaintext remains.
		default:
			return json.RawMessage(item.Raw), true, nil
		}
	}
	raw, err := plaintextReasoning(item)
	return raw, true, err
}

func plaintextReasoning(item gjson.Result) (json.RawMessage, error) {
	if !item.Get("summary.0").Exists() && !item.Get("content.0").Exists() && item.Get("content").Type != gjson.String {
		return nil, nil
	}
	// Never replay cross-provider or blank signatures. Keep explicit nulls and
	// all original plaintext fields.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(item.Raw), &fields); err != nil {
		return nil, err
	}
	for key, value := range fields {
		if strings.EqualFold(key, "encrypted_content") && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			delete(fields, key)
		}
	}
	return json.Marshal(fields)
}
