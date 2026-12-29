package traefikllmgateway

// builtinModelMeta is one LiteLLM-synced catalog entry; costs are micro-USD per
// million tokens. A zero field means no data. `make pricing-sync`
// (tools/pricing-sync) regenerates the table in pricing_data_gen.go.
type builtinModelMeta struct {
	ContextTokens             int
	InputCostPerMTokMicroUSD  int64
	OutputCostPerMTokMicroUSD int64
	// Cache prices; 0 means unknown, so billing falls back to the input price.
	CachedInputCostPerMTokMicroUSD int64
	CacheWriteCostPerMTokMicroUSD  int64
}
