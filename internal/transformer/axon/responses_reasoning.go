package axon

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/shared"
	"github.com/tidwall/gjson"
)

// AxonHub's Responses outbound emits only signed reasoning from Messages.
// Give its native input merger the plaintext items at their original positions
// so that content, summary parts and IDs survive without rebuilding the body.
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
			signature := item.Get("encrypted_content").String()
			if shared.DecodeOpenAIEncryptedContent(&signature) != nil {
				continue // The structured transformer owns valid encrypted items.
			}
			raw, err := plaintextReasoning(item)
			if err != nil {
				return err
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
	if len(fragments) == 0 {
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

func plaintextReasoning(item gjson.Result) (json.RawMessage, error) {
	if !item.Get("summary.0").Exists() && !item.Get("content.0").Exists() && item.Get("content").Type != gjson.String {
		return nil, nil
	}
	// Never replay an unrecognized signature, including empty strings. Keep
	// explicit nulls and all original plaintext fields.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(item.Raw), &fields); err != nil {
		return nil, err
	}
	for key, value := range fields {
		if strings.EqualFold(key, "encrypted_content") && string(value) != "null" {
			delete(fields, key)
		}
	}
	return json.Marshal(fields)
}
