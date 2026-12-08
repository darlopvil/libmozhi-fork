package libmozhi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// ============================================================================
// GROQ ENGINE — isla autónoma. No comparte código con otros engines.
// Traducción + diccionario/paráfrasis (chat) + TTS (en/ar).
// ============================================================================

// groqChat: llamada al endpoint chat OpenAI-compatible de Groq. A 503 is
// retried; a 429 moves on to the next model of the list (groqRateLimited).
func groqChat(baseURL, key, prefs, systemPrompt, userText string, temperature float64) (string, error) {
	var lastErr error
	refreshed := false
	var backoff time.Duration // after a 503 or a network error, not after a 429
	for attempt := 0; attempt < groqModelCount(prefs)+2; attempt++ {
		if backoff > 0 {
			time.Sleep(backoff)
			backoff = 0
		}
		model, err := groqPickModel(baseURL, key, prefs)
		if err != nil {
			return "", err
		}
		payload, err := json.Marshal(map[string]interface{}{
			"model": model,
			"messages": []map[string]string{
				{"role": "system", "content": systemPrompt},
				{"role": "user", "content": userText},
			},
			"temperature": temperature,
		})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequest("POST", baseURL+"/chat/completions", strings.NewReader(string(payload)))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")

		res, err := groqHTTP.Do(req)
		if err != nil {
			lastErr = err
			backoff = time.Duration(attempt+1) * time.Second
			continue
		}
		out, readErr := io.ReadAll(res.Body)
		res.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if res.StatusCode == 429 {
			lastErr = groqRateLimited(model, res, out)
			continue
		}
		if res.StatusCode == 503 {
			lastErr = errors.New("groq api error: " + res.Status)
			backoff = time.Duration(attempt+1) * time.Second
			continue
		}
		if res.StatusCode != 200 || !gjson.ValidBytes(out) {
			apiErr := errors.New("groq api error: " + res.Status)
			// Decommissioned or unknown model: retry once with the next one.
			if !refreshed && groqModelGone(model, res.StatusCode, out) {
				refreshed = true
				lastErr = apiErr
				continue
			}
			return "", apiErr
		}
		return gjson.GetBytes(out, "choices.0.message.content").String(), nil
	}
	return "", lastErr
}

// groqStripJSONFences: quita ```json ... ``` si el modelo envolvió la respuesta.
func groqStripJSONFences(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

func translateGroq(to string, from string, text string) (LangOut, error) {
	FromOrig := from
	ToOrig := to
	if err := validateLanguagePair(langListGroq("sl"), langListGroq("tl"), from, to); err != nil {
		return LangOut{}, err
	}

	var langout LangOut
	langout.Engine = "groq"
	langout.SourceLang = FromOrig
	langout.TargetLang = ToOrig

	key := os.Getenv("MOZHI_GROQ_API_KEY")
	if key == "" {
		return LangOut{}, errors.New("groq engine requires MOZHI_GROQ_API_KEY")
	}
	baseURL := os.Getenv("MOZHI_GROQ_BASE_URL")
	if baseURL == "" {
		baseURL = "https://api.groq.com/openai/v1"
	}
	// Comma-separated preference list; the first model Groq still lists as
	// active is used (see groqPickModel).
	model := os.Getenv("MOZHI_GROQ_MODEL")

	targetName := to
	for _, l := range langListGroq("tl") {
		if l.Id == to {
			targetName = l.Name
			break
		}
	}
	srcName := "the source language"
	if from != "auto" {
		for _, l := range langListGroq("sl") {
			if l.Id == from {
				srcName = l.Name
				break
			}
		}
	}

	// 1) Traducción.
	transSystem := "You are a professional translator. Translate the user's text from " + srcName + " into " + targetName + ". Produce a faithful and natural translation: preserve the original meaning, tone and register, do not add, omit or explain anything. Output ONLY the translated text, with no quotes, no notes and no preamble."
	translated, err := groqChat(baseURL, key, model, transSystem, text, 0.3)
	if err != nil {
		return LangOut{}, err
	}
	langout.OutputText = strings.TrimSpace(translated)

	// 2) Diccionario / paráfrasis (texto corto).
	if len(strings.Fields(text)) <= 8 {
		dictSystem := "You are a bilingual lexical assistant. Translating from " + srcName + " into " + targetName + ". Analyze the user text and return ONLY a JSON object (no markdown, no preamble) with this exact shape: {\"senses\":[{\"word\":\"<alt translation / sense / paraphrase>\",\"examples\":[{\"src\":\"<example in source lang>\",\"dst\":\"<its target translation>\"}]}],\"synonyms\":[\"<synonyms of the main translation, in target lang>\"],\"antonyms\":[\"<antonyms in target lang>\"]}. Rules: if the text is a single WORD or very short phrase, give its different SENSES (up to 5) with example sentences each, plus synonyms and antonyms. If it is a full SENTENCE, give up to 4 natural PARAPHRASES as senses (word = the paraphrase), with the paraphrase as src and its translation as dst; synonyms/antonyms may be empty. Always output valid JSON only."
		if raw, derr := groqChat(baseURL, key, model, dictSystem, text, 0.3); derr == nil {
			raw = groqStripJSONFences(raw)
			if gjson.Valid(raw) {
				parsed := gjson.Parse(raw)
				for _, sense := range parsed.Get("senses").Array() {
					var wc WordChoices
					wc.Word = sense.Get("word").String()
					for _, ex := range sense.Get("examples").Array() {
						src := ex.Get("src").String()
						dst := ex.Get("dst").String()
						if src == "" && dst == "" {
							continue
						}
						wc.ExamplesSource = append(wc.ExamplesSource, src)
						wc.ExamplesTarget = append(wc.ExamplesTarget, dst)
					}
					if wc.Word != "" {
						langout.WordChoices = append(langout.WordChoices, wc)
					}
				}
				for _, s := range parsed.Get("synonyms").Array() {
					if s.String() != "" {
						langout.TargetSynonyms = append(langout.TargetSynonyms, s.String())
					}
				}
				for _, a := range parsed.Get("antonyms").Array() {
					if a.String() != "" {
						langout.TargetAntonyms = append(langout.TargetAntonyms, a.String())
					}
				}
			}
		}
	}

	return langout, nil
}

// groqTTSModels: Groq TTS (Orpheus) only speaks English and Arabic.
var groqTTSModels = map[string]string{
	"en": "canopylabs/orpheus-v1-english",
	"ar": "canopylabs/orpheus-arabic-saudi",
}

// ttsGroq: síntesis de voz. Groq TTS (Orpheus) sólo soporta inglés y árabe.
func ttsGroq(lang string, text string) ([]byte, error) {
	model, ok := groqTTSModels[lang]
	if !ok {
		return []byte(""), errors.New("groq tts: unsupported language")
	}

	key := os.Getenv("MOZHI_GROQ_API_KEY")
	if key == "" {
		return []byte(""), errors.New("groq tts requires MOZHI_GROQ_API_KEY")
	}
	baseURL := os.Getenv("MOZHI_GROQ_BASE_URL")
	if baseURL == "" {
		baseURL = "https://api.groq.com/openai/v1"
	}
	voice := os.Getenv("MOZHI_GROQ_TTS_VOICE")
	if voice == "" {
		voice = "diana" // autumn diana hannah austin daniel troy
	}

	payloadMap := map[string]interface{}{
		"model":           model,
		"input":           text,
		"voice":           voice,
		"response_format": "wav",
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return []byte(""), err
	}

	req, err := http.NewRequest("POST", baseURL+"/audio/speech", strings.NewReader(string(payload)))
	if err != nil {
		return []byte(""), err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	res, err := groqHTTP.Do(req)
	if err != nil {
		return []byte(""), err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return []byte(""), err
	}
	if res.StatusCode == 429 {
		kind, wait := groqLimitInfo(res, data)
		return []byte(""), fmt.Errorf("groq tts: %s hit its %s (try again in %s)", model, kind, wait)
	}
	if len(data) < 4 || string(data[0:4]) != "RIFF" {
		return []byte(""), errors.New("groq tts: no audio returned (" + res.Status + ")")
	}
	return data, nil
}

// groqHTTP: own HTTP client with a timeout (http.DefaultClient never gives up).
var groqHTTP = &http.Client{Timeout: 15 * time.Second}

// ---------------------------------------------------------------------------
// Groq model selection. MOZHI_GROQ_MODEL is a comma-separated preference
// list; the first id Groq still lists as active is used, so a decommissioned
// model falls through to the next one without touching the .env.
// ---------------------------------------------------------------------------

// Both currently active on Groq's free tier. gpt-oss-safeguard is left out
// on purpose: it is a safety classifier, not a chat model.
const groqDefaultModels = "openai/gpt-oss-20b,openai/gpt-oss-120b"

const (
	groqCatalogTTL = 24 * time.Hour
	groqRefreshGap = time.Minute
	groqGoneTTL    = 24 * time.Hour
)

var groqCatalog struct {
	sync.Mutex
	active  map[string]bool
	fetched time.Time
	tried   time.Time
	gone    map[string]time.Time // id -> skipped until
	why     map[string]string    // id -> why it is skipped
}

func groqFetchModels(baseURL, key string) (map[string]bool, error) {
	req, err := http.NewRequest("GET", baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := groqHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 || !gjson.ValidBytes(body) {
		return nil, errors.New("groq models list error: " + res.Status)
	}
	active := map[string]bool{}
	for _, m := range gjson.GetBytes(body, "data").Array() {
		if a := m.Get("active"); a.Exists() && !a.Bool() {
			continue
		}
		active[m.Get("id").String()] = true
	}
	return active, nil
}

// groqPickModel returns the first preferred model that is currently usable.
// If Groq's list can't be fetched, preferences are tried in order as is.
func groqPickModel(baseURL, key, prefs string) (string, error) {
	if strings.TrimSpace(prefs) == "" {
		prefs = groqDefaultModels
	}
	c := &groqCatalog
	c.Lock()
	defer c.Unlock()

	now := time.Now()
	stale := c.active == nil || now.Sub(c.fetched) > groqCatalogTTL
	if stale && now.Sub(c.tried) > groqRefreshGap {
		c.tried = now
		if active, err := groqFetchModels(baseURL, key); err == nil {
			c.active, c.fetched = active, now
		}
	}
	var skipped []string
	for _, id := range strings.Split(prefs, ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if until, ok := c.gone[id]; ok && now.Before(until) {
			skipped = append(skipped, id+": "+c.why[id]+", until "+until.UTC().Format("15:04")+" UTC")
			continue
		}
		if c.active == nil || c.active[id] {
			return id, nil
		}
		skipped = append(skipped, id+": not offered by Groq")
	}
	return "", errors.New("groq: none of the configured models is available (" + strings.Join(skipped, "; ") + ")")
}

// groqModelCount is the number of models in prefs (the default list when
// empty).
func groqModelCount(prefs string) int {
	if strings.TrimSpace(prefs) == "" {
		prefs = groqDefaultModels
	}
	n := 0
	for _, id := range strings.Split(prefs, ",") {
		if strings.TrimSpace(id) != "" {
			n++
		}
	}
	return n
}

// groqSkip skips model until until, saying why.
func groqSkip(model string, until time.Time, why string) {
	c := &groqCatalog
	c.Lock()
	defer c.Unlock()
	if c.gone == nil {
		c.gone, c.why = map[string]time.Time{}, map[string]string{}
	}
	if c.why == nil {
		c.why = map[string]string{}
	}
	c.gone[model], c.why[model] = until, why
}

// Groq's free tier limits every model on its own, per minute and per day
// (from 14-dec-2026: 10 requests a minute and 100 a day). A 429 says which
// limit was hit and when it frees up: "... on requests per day (RPD): Limit
// 100, Used 100, Requested 1. Please try again in 14m24s". The message also
// names the organization, so it is never passed on as is.
var (
	groqRetryIn  = regexp.MustCompile(`try again in ((?:[0-9.]+(?:ms|h|m|s))+)`)
	groqLimitIDs = []struct{ tag, kind string }{
		{"(RPD)", "requests-per-day limit"}, {"(RPM)", "requests-per-minute limit"},
		{"(TPD)", "tokens-per-day limit"}, {"(TPM)", "tokens-per-minute limit"},
		{"(ASH)", "audio-seconds-per-hour limit"}, {"(ASD)", "audio-seconds-per-day limit"},
	}
)

// groqLimitInfo returns which limit a 429 hit and how long until it frees up
// (the retry-after header, else the message; a minute when neither says).
func groqLimitInfo(res *http.Response, body []byte) (kind string, wait time.Duration) {
	msg := gjson.GetBytes(body, "error.message").String()
	kind = "rate limit"
	for _, l := range groqLimitIDs {
		if strings.Contains(msg, l.tag) {
			kind = l.kind
		}
	}
	if s, err := strconv.ParseFloat(res.Header.Get("retry-after"), 64); err == nil && s > 0 {
		wait = time.Duration(s * float64(time.Second))
	} else if m := groqRetryIn.FindStringSubmatch(msg); m != nil {
		wait, _ = time.ParseDuration(m[1])
	}
	if wait <= 0 {
		wait = time.Minute
	}
	return kind, wait.Round(time.Second)
}

// groqRateLimited handles a 429 of a chat model: the model is skipped until
// its limit frees up, so the next one of the list takes over (with the
// 14-dec-2026 limits, gpt-oss-120b's 100 a day after gpt-oss-20b's).
func groqRateLimited(model string, res *http.Response, body []byte) error {
	kind, wait := groqLimitInfo(res, body)
	groqSkip(model, time.Now().Add(wait), kind)
	return fmt.Errorf("groq: %s hit its %s (try again in %s)", model, kind, wait)
}

// groqModelGone reports whether Groq rejected the model itself (decommissioned
// or unknown). If so the model is skipped and Groq's list is refreshed.
func groqModelGone(model string, status int, body []byte) bool {
	code := gjson.GetBytes(body, "error.code").String()
	if status != 404 && code != "model_decommissioned" && code != "model_not_found" {
		return false
	}
	groqSkip(model, time.Now().Add(groqGoneTTL), "retired")
	c := &groqCatalog
	c.Lock()
	c.fetched = time.Time{}
	c.Unlock()
	return true
}
