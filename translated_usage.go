package traefikllmgateway

// openAIUsageMap is the "usage" object of a translated chat response.
func openAIUsageMap(u usage) map[string]any {
	m := map[string]any{
		"prompt_tokens":     u.prompt,
		"completion_tokens": u.completion,
		"total_tokens":      u.total(),
	}
	if u.cached > 0 {
		m["prompt_tokens_details"] = map[string]any{"cached_tokens": u.cached}
	}
	return m
}

// anthropicUsageMap is the "usage" object of a translated /v1/messages response.
// Anthropic's input_tokens excludes cache reads, which OpenAI's prompt_tokens includes.
func anthropicUsageMap(prompt, cached, output int64) map[string]any {
	if cached > prompt {
		cached = prompt
	}
	m := map[string]any{"input_tokens": prompt - cached, "output_tokens": output}
	if cached > 0 {
		m["cache_read_input_tokens"] = cached
	}
	return m
}
