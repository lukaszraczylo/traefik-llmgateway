package traefikllmgateway

import (
	"strings"
	"unicode/utf8"
)

const (
	smartAskScanMax       = 400
	smartParagraphCap     = 32
	smartPasteDensity     = 60
	smartPasteMinBytes    = 64
	smartPasteSingleLine  = 400
	smartPasteShortLines  = 6
	smartPasteShortMean   = 40
	smartNonLatinPerMille = 200
	smartToolResultEdge   = 2048
	// smartToolFailScan is how many of the newest tool results the failure signal reads.
	smartToolFailScan     = 3
	smartChitchatMaxBytes = 240
	smartForeignMinBytes  = 24
	smartFenceMarker      = "```"
	smartParagraphBreak   = "\n\n"
	// smartAskTextCap keeps 16 KB of head and tail of the ask; the code bonus saturates at 20 KB of paste.
	smartAskTextCap = 32768
)

// Intent ids are ordered by their base score so a higher id wins a tie between matches.
const (
	smartIntentUnknown = iota
	smartIntentChitchat
	smartIntentRewrite
	smartIntentEdit
	smartIntentDebug
	smartIntentDesign
	smartIntentMath
	smartIntentCount
)

var smartIntentNames = [smartIntentCount]string{"unknown", "chitchat", "rewrite", "edit", "debug", "design", "math"}

// smartIntentPos places each intent on the router's ladder, in thousandths of a tier
// step: 0 is score 0, 1000 is the first boundary above tier 0 and 2000 the top boundary.
var smartIntentPos = [smartIntentCount]int{0, 0, 400, 1000, 1500, 1800, 2000}

// Evidence tables are English only and lowercase; non-English text is handled structurally.
var (
	smartRewriteMarkers = []string{"summar", "rewrite", "rephrase", "translate", "proofread", "shorten", "tl;dr", "paraphras"}
	// Strong edit verbs count without a paste; weak ones need code or tools in the request.
	smartEditStrongMarkers = []string{"implement", "refactor", "rename", "write a"}
	smartEditWeakMarkers   = []string{"add ", "create ", "change ", "convert "}
	smartDebugMarkers      = []string{"fail", "crash", "bug", "broken", "not working", "doesn't work", "why is", "why does"}
	smartDesignMarkers     = []string{"architecture", "design", "trade-off", "tradeoff", "approach", "migrat", "schema", "strategy", "should we", "good idea", "recommend", " versus ", " vs ", "which is better"}
	// Math markers carry a leading space so "improve" and "approve" do not match "prove".
	smartMathMarkers = []string{" prove", " theorem", " lemma", " derive", " invariant", " show that", " induction", " undecidab",
		" recurrence", " closed form", " critical point", " injective", " bijective", " converge", "complexity of", " proof ", " proofs", " functional equation", " continuous on"}
	// smartEnglishWords are padded with spaces so they only match whole words; short words
	// that are common in other Latin-script languages (a, i, to, do, in) are left out.
	smartEnglishWords = []string{" the ", " and ", " of ", " is ", " it ", " you ", " me ", " my ", " how ", " what ", " why ", " can ", " this ", " that ", " with ", " for ", " are "}
	// A strong signature marks a paragraph as a log on its own; a weak one needs the paragraph to look like a paste.
	smartStrongLogSigs = []string{"Traceback (most recent", "panic:", "\tat ", "npm ERR!", "error[E", "exit status"}
	smartWeakLogSigs   = []string{"error:", "FAIL", "Exception", "SyntaxError"}
	// smartToolFailSigs are failure markers of test, build and hang output; they count in tool results only.
	smartToolFailSigs = []string{
		"WARNING: DATA RACE", "--- FAIL", "FAIL\t", "undefined:", "cannot use", "error TS", "timed out", "deadline exceeded", "context deadline",
		"[semacquire", "[chan receive", "AssertionError",
	}
	smartPasteChars    = []string{"{", "}", ";", "(", ")", "=", "<", ">", "|", "\t", "    "}
	smartListMarkers   = []string{"\n1.", "\n2.", "\n- ", "\n* "}
	smartQuestionMarks = []string{"?", "？", "؟"}
)

// smartFeatures is what the v2 scorer reads: structure of the newest real ask, never the history.
type smartFeatures struct {
	// prose is the ask without fenced code and paste paragraphs; lower is its lowercase form.
	prose, lower string
	// wholeAsk is the stripped ask before any cap.
	wholeAsk string
	system   string
	// sysHead and ask are raw heads of the system text and newest ask, for the decision model.
	sysHead, ask string
	// mathHits lists the math markers in the ask; set only when the math intent was noted.
	mathHits []string
	// mathSyms holds the formula symbols of the ask when it has any.
	mathSyms    []string
	intent      int
	hard        int
	codeBytes   int
	logBytes    int
	msgCount    int
	questions   int
	toolSeen    int
	lists       int
	promptBytes int
	outTokens   int64
	askBytes    int
	jsonMode    int
	nonLatin    bool
	// foreign marks prose the English markers cannot classify.
	foreign      bool
	truncated    bool
	toolLoopTurn bool
	toolErr      bool
	// anchoredFail selects the tool failure rule.
	anchoredFail bool
	// toolFail is set when any of the newest tool results shows a failure, not only the last one.
	toolFail bool
	hasTools bool
	toolHist bool
	hasImage bool
	found    bool
	// history is set when the ask follows earlier conversation turns.
	history    bool
	mathStruct bool
	// intentSpread is set when two matched intents sit far apart on the ladder.
	intentSpread bool
	// easy marks a trivial ask; native marks a greeting or rewrite worded in a language the English
	// markers cannot read. hard (above) is the weighted count of hard-subject terms.
	easy   bool
	native bool
	// capTail is set when a capped ask keeps its end as well as its head.
	capTail bool
	// rewrite marks a transform ask whose supplied text, however long, is not what makes it hard.
	rewrite bool
}

const (
	smartJSONNone = iota
	smartJSONObject
	smartJSONSchema
)

// extractSmartV2 finds the newest real user ask with a role-only backward scan and
// splits it into prose and pasted material.
func extractSmartV2(req map[string]any, endpoint string) smartFeatures {
	return extractSmartV2Strip(req, endpoint, nil)
}

// extractSmartV2Strip is extractSmartV2 with the listed tag blocks removed from the ask.
func extractSmartV2Strip(req map[string]any, endpoint string, strip []string) smartFeatures {
	return extractSmartV2Cap(req, endpoint, strip, 0, false)
}

// extractSmartV2Cap is extractSmartV2Strip with the ask prose cut to proseCap bytes; 0 keeps the default cap.
// mathStrict reads formula symbols from the prose only and needs two weak math markers.
func extractSmartV2Cap(req map[string]any, endpoint string, strip []string, proseCap int, mathStrict bool) smartFeatures {
	return extractSmartV2Sample(req, endpoint, strip, proseCap, mathStrict, false, true)
}

// extractSmartV2Sample is extractSmartV2Cap where capTail keeps the end of the capped prose too.
func extractSmartV2Sample(req map[string]any, endpoint string, strip []string, proseCap int, mathStrict, capTail, anchored bool) smartFeatures {
	f := smartFeatures{capTail: capTail, anchoredFail: anchored}
	if tools, ok := req["tools"].([]any); ok && len(tools) > 0 {
		f.hasTools = true
	}
	chars, images := smartPromptSize(req, endpoint)
	f.promptBytes = chars
	f.hasImage = images > 0
	f.outTokens = requestedOutputTokens(req, endpoint)
	f.jsonMode = smartJSONModeOf(req)
	if endpoint == cacheEndpointMessages {
		f.system, _, _ = smartContentText(req["system"])
	}

	msgs, _ := req["messages"].([]any)
	f.msgCount = len(msgs)
	if f.system == "" && len(msgs) > 0 {
		if first, ok := msgs[0].(map[string]any); ok {
			if role, _ := first["role"].(string); role == "system" || role == "developer" {
				f.system, _, _ = smartContentText(first["content"])
			}
		}
	}
	f.sysHead = smartRuneHead(f.system, decisionSystemCap)
	f.system = boundSmartText(f.system, smartSystemCap)

	ask := f.findAsk(msgs, strip)
	if !f.found {
		f.truncated = len(msgs) > smartAskScanMax
		return f
	}
	f.ask = smartRuneHead(ask, decisionAskCap)
	f.askBytes = len(ask)
	f.wholeAsk = ask
	f.splitAsk(ask, proseCap, mathStrict)
	f.classifyIntent(mathStrict)
	return f
}

// smartRuneHead returns the first limit bytes of s, moved back to a rune start.
func smartRuneHead(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// findAsk scans newest first for the user message that carries text and no tool
// parts, and records tool-loop state on the way. It avoids `continue` inside the
// switch: yaegi v0.16.1 ends the whole loop there.
func (f *smartFeatures) findAsk(msgs []any, strip []string) string {
	stop := len(msgs) - smartAskScanMax
	if stop < 0 {
		stop = 0
	}
	for i := len(msgs) - 1; i >= stop; i-- {
		var msg map[string]any
		var ok bool
		msg, ok = msgs[i].(map[string]any)
		if !ok {
			continue
		}
		newest := i == len(msgs)-1
		var calls []any
		var isList bool
		calls, isList = msg["tool_calls"].([]any)
		if isList && len(calls) > 0 {
			f.toolHist = true
		}
		var role string
		role, _ = msg["role"].(string)
		switch role {
		case "tool", "function":
			f.toolHist = true
			f.noteToolResult(msg["content"], true, newest)
		case "user":
			text, _, toolParts := smartContentText(msg["content"])
			if len(strip) > 0 && !toolParts {
				text = smartStripTags(text, strip)
			}
			if toolParts {
				f.toolHist = true
				f.noteToolResult(msg["content"], false, newest)
			} else if text != "" {
				f.found = true
				f.history = i > leadingSystemCount(msgs)
				return text
			}
		}
	}
	return ""
}

// resultFailed applies the router's tool failure rule. output says that content is one tool's
// output, not a user message.
func (f *smartFeatures) resultFailed(content any, output bool) bool {
	if !f.anchoredFail {
		return smartToolResultFailed(content)
	}
	if output {
		return smartToolOutputFailed(content)
	}
	return smartToolResultFailedAnchored(content)
}

// noteToolResult records the loop state and, for the newest few results, whether they failed.
func (f *smartFeatures) noteToolResult(content any, output, newest bool) {
	if newest {
		f.toolLoopTurn = true
	}
	if f.toolSeen >= smartToolFailScan {
		return
	}
	f.toolSeen++
	failed := f.resultFailed(content, output)
	if newest {
		f.toolErr = failed
	}
	if failed {
		f.toolFail = true
	}
}

func leadingSystemCount(msgs []any) int {
	if len(msgs) == 0 {
		return 0
	}
	first, ok := msgs[0].(map[string]any)
	if !ok {
		return 0
	}
	if role, _ := first["role"].(string); role == "system" || role == "developer" {
		return 1
	}
	return 0
}

func smartJSONModeOf(req map[string]any) int {
	rf, ok := req["response_format"].(map[string]any)
	if !ok {
		return smartJSONNone
	}
	typ, _ := rf["type"].(string)
	switch typ {
	case "json_schema":
		return smartJSONSchema
	case "json_object":
		return smartJSONObject
	}
	return smartJSONNone
}

// smartToolResultFailed reports an Anthropic is_error result, else a log signature
// in the head or tail of a result text.
func smartToolResultFailed(content any) bool {
	switch c := content.(type) {
	case string:
		return smartEdgeHasLog(c)
	case []any:
		for i := 0; i < len(c); i++ {
			var part map[string]any
			var ok bool
			part, ok = c[i].(map[string]any)
			if !ok {
				continue
			}
			var typ string
			typ, _ = part["type"].(string)
			if typ != "tool_result" {
				continue
			}
			var bad bool
			bad, _ = part["is_error"].(bool)
			if bad {
				return true
			}
			if smartToolResultFailed(part["content"]) {
				return true
			}
		}
	}
	return false
}

func smartEdgeHasLog(s string) bool {
	if len(s) > 2*smartToolResultEdge {
		s = s[:smartToolResultEdge] + "\n" + s[len(s)-smartToolResultEdge:]
	}
	return containsAnySmart(s, smartStrongLogSigs) || containsAnySmart(s, smartWeakLogSigs) || containsAnySmart(s, smartToolFailSigs)
}

// splitAsk separates prose from fenced code and paste paragraphs and records the
// structural sizes. Odd fence segments are code. A positive proseCap cuts the prose with smartCapAsk.
func (f *smartFeatures) splitAsk(text string, proseCap int, mathStrict bool) {
	text = boundSmartText(text, smartAskTextCap)
	if mathStrict {
		f.mathSyms = smartMathSymbolHits(text, true)
	} else {
		f.mathStruct = containsSmartMathSymbol(text)
		if f.mathStruct {
			f.mathSyms = smartMathSymbolHits(text, false)
		}
	}
	segs := strings.Split(text, smartFenceMarker)
	var parts []string
	paragraphs := 0
	for i := 0; i < len(segs); i++ {
		seg := segs[i]
		if i%2 == 1 {
			f.addPaste(len(seg), containsAnySmart(seg, smartStrongLogSigs) || containsAnySmart(seg, smartWeakLogSigs))
			continue
		}
		left := smartParagraphCap - paragraphs
		if left < 1 {
			left = 1
		}
		paras := strings.SplitN(seg, smartParagraphBreak, left)
		for j := 0; j < len(paras); j++ {
			p := paras[j]
			if strings.TrimSpace(p) == "" {
				continue
			}
			paragraphs++
			isPaste, isLog := smartPasteKind(p)
			if !isPaste {
				parts = append(parts, p)
				continue
			}
			f.addPaste(len(p), isLog)
			// The question often trails a paste with no blank line between them.
			if tail := smartTrailingAsk(p); tail != "" {
				parts = append(parts, tail)
			}
		}
	}
	joined := strings.Join(parts, smartParagraphBreak)
	if proseCap > 0 {
		f.prose = smartCapAsk(joined, proseCap, f.capTail)
	} else {
		f.prose = boundSmartText(joined, smartTextCap)
	}
	f.lower = strings.ToLower(f.prose)
}

func (f *smartFeatures) addPaste(n int, isLog bool) {
	if isLog {
		f.logBytes += n
		return
	}
	f.codeBytes += n
}

// smartPasteKind reports whether a paragraph is pasted material and whether it is a log.
// It uses plain locals: yaegi v0.16.1 keeps named results from the previous call.
func smartPasteKind(p string) (bool, bool) {
	if containsAnySmart(p, smartStrongLogSigs) {
		return true, true
	}
	n := len(p)
	lines := strings.Count(p, "\n") + 1
	paste := false
	if n >= smartPasteMinBytes && (lines >= 2 || n >= smartPasteSingleLine) {
		hits := 0
		for i := 0; i < len(smartPasteChars); i++ {
			hits += strings.Count(p, smartPasteChars[i])
		}
		paste = hits*smartPerMille >= n*smartPasteDensity
	}
	if !paste && lines >= smartPasteShortLines && n/lines < smartPasteShortMean && !containsAnySmart(p, smartListMarkers) {
		paste = true
	}
	if !paste {
		return false, false
	}
	return true, containsAnySmart(p, smartWeakLogSigs)
}

// smartTrailingAsk returns the last line of a paste paragraph when it reads as a sentence.
func smartTrailingAsk(p string) string {
	cut := strings.LastIndex(p, "\n")
	if cut < 0 {
		return ""
	}
	last := strings.TrimSpace(p[cut+1:])
	if last == "" {
		return ""
	}
	if isPaste, _ := smartPasteKind(last); isPaste || containsAnySmart(last, smartStrongLogSigs) {
		return ""
	}
	if strings.Count(last, " ") < 2 {
		return ""
	}
	for i := 0; i < len(smartPasteChars)-1; i++ {
		if strings.Contains(last, smartPasteChars[i]) {
			return ""
		}
	}
	return last
}

// classifyIntent picks the highest-ranked intent whose evidence the prose shows and
// derives the language-agnostic signals.
func (f *smartFeatures) classifyIntent(mathStrict bool) {
	text := f.lower
	padded := " " + text + " "
	pasted := f.codeBytes > 0 || f.logBytes > 0
	best := smartIntentUnknown
	lo, hi, matched := smartIntentPos[smartIntentMath], 0, 0
	note := func(intent int) {
		matched++
		if intent > best {
			best = intent
		}
		if pos := smartIntentPos[intent]; pos < lo {
			lo = pos
		}
		if pos := smartIntentPos[intent]; pos > hi {
			hi = pos
		}
	}
	if len(f.prose) < smartChitchatMaxBytes && !pasted && containsAnySmart(text, smartSimpleMarkers) {
		note(smartIntentChitchat)
	}
	if containsAnySmart(text, smartRewriteMarkers) {
		note(smartIntentRewrite)
	}
	if containsAnySmart(text, smartEditStrongMarkers) || ((f.codeBytes > 0 || f.hasTools || f.toolHist) && containsAnySmart(text, smartEditWeakMarkers)) {
		note(smartIntentEdit)
	}
	if f.logBytes > 0 || containsAnySmart(text, smartDebugMarkers) || isSmartFailureAsk(text) {
		note(smartIntentDebug)
	}
	if containsAnySmart(text, smartDesignMarkers) {
		note(smartIntentDesign)
	}
	if mathStrict {
		if hits := smartMathHits(padded, f.mathSyms); len(hits) > 0 && !smartWeakMathHit(hits) {
			note(smartIntentMath)
			f.mathHits = hits
		}
	} else if containsAnySmart(padded, smartMathMarkers) || f.mathStruct {
		note(smartIntentMath)
		f.mathHits = smartMathHits(padded, f.mathSyms)
	}
	f.scanHard()
	if (f.easy || f.native) && f.hard == 0 && best <= smartIntentDebug && (!pasted || f.easy) {
		best = smartIntentChitchat
		matched = 0
	}
	f.scanRewrite()
	if f.rewrite && best <= smartIntentDesign {
		best, matched = smartIntentRewrite, 0
		if containsAnySmart(text, smartFidelityMarkers) || hasAnySmartTerm(text, smartFormConstraints) {
			best = smartIntentEdit
		} else {
			f.easy = true
		}
	}
	f.intent = best
	f.intentSpread = matched >= 2 && hi-lo >= smartSpreadPos

	f.questions = 0
	for i := 0; i < len(smartQuestionMarks); i++ {
		f.questions += strings.Count(f.prose, smartQuestionMarks[i])
	}
	f.lists = 0
	for i := 0; i < len(smartListMarkers); i++ {
		f.lists += strings.Count(f.prose, smartListMarkers[i])
	}
	if n := len(f.prose); n > 0 {
		f.nonLatin = (n-utf8.RuneCountInString(f.prose))*smartPerMille/n > smartNonLatinPerMille
	}
	if best == smartIntentUnknown && len(f.prose) >= smartForeignMinBytes {
		f.foreign = f.nonLatin || !containsAnySmart(padded, smartEnglishWords)
	}
}

// smartSpreadPos is the position gap that counts as two clearly different asks.
const smartSpreadPos = 1000

// routineToolStep reports a tool-loop turn that follows a short, plainly worded ask: the newest
// message is passing tool output, with no failure in the newest tool results and no hard subject. Tools and history
// depth alone do not make such a step hard.
func (f *smartFeatures) routineToolStep() bool {
	return f.toolLoopTurn && !f.toolFail && f.found && !f.foreign && f.hard == 0 &&
		f.intent <= smartIntentRewrite && len(f.prose) < smartShortProseBytes
}
