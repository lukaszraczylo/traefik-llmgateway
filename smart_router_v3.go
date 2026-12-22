package traefikllmgateway

import (
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"sync/atomic"
)

const (
	// smartV3Buckets is the hashed vocabulary size; a power of two so the bucket is a mask of the hash.
	smartV3Buckets = 8192
	// smartV3HeadBytes and smartV3TailBytes bound the prose the model reads: the ask opens or closes a long message.
	smartV3HeadBytes = 1536
	smartV3TailBytes = 512
	smartV3MaxTokens = 480
	// smartV3StemBytes is the prefix length that stands in for a stem, so inflected forms share a bucket.
	smartV3StemBytes = 5
	// smartV3CJKLead is the first UTF-8 lead byte of the scripts written without spaces.
	smartV3CJKLead = 0xe3
	smartV3CJKLast = 0xed
	// smartV3HardMax caps the hard-subject count, which is only informative while small.
	smartV3HardMax = 4
	// smartV3ShadowEvery samples the v3 shadow: scoring every request costs about as much as v2 itself under yaegi.
	smartV3ShadowEvery = 8
	// smartV3Shape marks shape tokens, which no word can collide with before hashing.
	smartV3Shape = "\x01"
)

// smartV3Pad puts spaces around punctuation so strings.Fields splits it off. A Replacer and Fields run
// compiled under yaegi; a per-byte loop would be interpreted and miss the throughput gate.
var smartV3Pad = strings.NewReplacer(
	".", " . ", ",", " , ", ";", " ; ", ":", " : ", "!", " ! ", "?", " ? ", "(", " ( ", ")", " ) ",
	"[", " [ ", "]", " ] ", "{", " { ", "}", " } ", "<", " < ", ">", " > ", "\"", " \" ", "'", " ' ",
	"`", " ` ", "/", " / ", "\\", " \\ ", "=", " = ", "+", " + ", "*", " * ", "|", " | ", "-", " - ",
	"，", " ， ", "。", " 。 ", "？", " ？ ", "、", " 、 ", "؟", " ؟ ",
)

// smartV3Text is the bounded lowercase prose the model reads.
func smartV3Text(prose string) string {
	if len(prose) > smartV3HeadBytes+smartV3TailBytes {
		prose = prose[:smartV3HeadBytes] + " " + prose[len(prose)-smartV3TailBytes:]
	}
	return strings.ToLower(strings.ToValidUTF8(prose, " "))
}

// v3Features returns the distinct feature buckets of the ask in first-seen order.
func (f *smartFeatures) v3Features() []int {
	seen := make(map[int]bool, smartV3MaxTokens)
	out := make([]int, 0, smartV3MaxTokens)
	add := func(token string) {
		b := int(crc32.ChecksumIEEE([]byte(token)) & (smartV3Buckets - 1))
		if !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	add(smartV3Shape + "len" + strconv.Itoa(bits.Len(uint(len(f.prose)))))
	add(smartV3Shape + "code" + strconv.Itoa(bits.Len(uint(f.codeBytes))/2))
	add(smartV3Shape + "log" + strconv.Itoa(bits.Len(uint(f.logBytes))/3))
	if f.nonLatin {
		add(smartV3Shape + "nonlatin")
	}
	add(smartV3Shape + "intent" + smartIntentNames[f.intent])
	add(smartV3Shape + "hard" + strconv.Itoa(smartMinInt(f.hard, smartV3HardMax)))
	if f.easy {
		add(smartV3Shape + "easy")
	}
	words := strings.Fields(smartV3Pad.Replace(smartV3Text(f.prose)))
	for i := 0; i < len(words) && len(out) < smartV3MaxTokens; i++ {
		w := words[i]
		if w[0] >= smartV3CJKLead && w[0] <= smartV3CJKLast {
			runes := strings.Split(w, "")
			for j := 0; j < len(runes) && len(out) < smartV3MaxTokens; j++ {
				add(runes[j])
				if j > 0 {
					add(runes[j-1] + runes[j])
				}
			}
		} else {
			add(w)
			if len(w) > smartV3StemBytes+1 {
				add(w[:smartV3StemBytes] + "~")
			}
		}
	}
	return out
}

// smartV3Model is the decoded linear model: one weight per bucket and head.
type smartV3Model struct {
	mid, top []byte
	// seen counts the requests offered to the shadow; it follows two slices, so it stays 64-bit aligned.
	seen uint64
}

// sampleShadow reports whether this request is one the v3 shadow scores, starting with the first.
func (m *smartV3Model) sampleShadow() bool {
	return atomic.AddUint64(&m.seen, 1)%smartV3ShadowEvery == 1
}

func loadSmartV3Model() (*smartV3Model, error) {
	mid, err := base64.StdEncoding.DecodeString(smartV3MidWeights)
	if err != nil {
		return nil, fmt.Errorf("llmgateway: smart router v3 model: %w", err)
	}
	top, err := base64.StdEncoding.DecodeString(smartV3TopWeights)
	if err != nil {
		return nil, fmt.Errorf("llmgateway: smart router v3 model: %w", err)
	}
	if len(mid) != smartV3Buckets || len(top) != smartV3Buckets {
		return nil, fmt.Errorf("llmgateway: smart router v3 model: got %d and %d weights, want %d", len(mid), len(top), smartV3Buckets)
	}
	return &smartV3Model{mid: mid, top: top}, nil
}

// smartV3Score maps an expected tier onto a router's ladder, so that the learned threshold t1 lands on
// score a (the first boundary) and t2 on score b (the top boundary).
func smartV3Score(t1, t2, a, b, e int) int {
	switch {
	case e < t1:
		return a * e / t1
	case e < t2:
		return a + (b-a)*(e-t1)/(t2-t1)
	}
	return b + (smartPerMille-b)*(e-t2)/(2*smartPerMille-t2)
}

// expected returns the expected tier of an ask in thousandths, 0..2000: the chance that it needs more
// than a small model plus the chance that it needs the strongest one.
func (m *smartV3Model) expected(buckets []int) int {
	mid, top := 0, 0
	for _, b := range buckets {
		mid += int(int8(m.mid[b])) // #nosec G115 -- the byte holds a two's complement int8
		top += int(int8(m.top[b])) // #nosec G115 -- the byte holds a two's complement int8
	}
	norm := math.Sqrt(float64(smartMaxInt(len(buckets), 1)))
	pMid := smartSigmoid(smartV3MidBias + smartV3MidScale*float64(mid)/norm)
	pTop := smartSigmoid(smartV3TopBias + smartV3TopScale*float64(top)/norm)
	return int((pMid + pTop) * smartPerMille)
}

func smartSigmoid(z float64) float64 {
	return 1 / (1 + math.Exp(-z))
}

// scoreSmartV3 scores the ask with the learned model on the router's own ladder. It adds no risk margin.
// A live verdict uses the calibrated thresholds, a shadow one the configured minScore.
func scoreSmartV3(rt *smartRouter, f *smartFeatures, live bool) smartVerdict {
	top := len(rt.tiers) - 1
	score := 0
	if top > 0 {
		score = smartV3Score(smartV3FirstAt, smartV3TopAt, rt.tiers[1].minScore, rt.tiers[top].minScore, rt.v3.expected(f.v3Features()))
	}
	rank := 0
	if live {
		rank = smartTierForScore(rt, score)
	} else {
		for i := 1; i <= top; i++ {
			if rt.tiers[i].minScore <= score {
				rank = i
			}
		}
	}
	return smartVerdict{reason: smartReasonScore, score: score, rank: rank, freeRank: rank}
}
