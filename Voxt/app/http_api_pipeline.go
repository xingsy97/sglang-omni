package main

// Full Voxt pipeline execution for HTTP API requests: speech recognition via
// fileasr + Transcribe's speech model, followed by Voxt's prompt composer
// (internal/compose), personal dictionary glossary, snippets, and the feature's
// configured language model (local Ollama / remote provider).

import (
	"bytes"
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sgl-project/sglang-omni/Voxt/internal/asr"
	"github.com/sgl-project/sglang-omni/Voxt/internal/compose"
	"github.com/sgl-project/sglang-omni/Voxt/internal/fileasr"
	"github.com/sgl-project/sglang-omni/Voxt/internal/hotkey"
	"github.com/sgl-project/sglang-omni/Voxt/internal/httpapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/i18n"
	"github.com/sgl-project/sglang-omni/Voxt/internal/lang"
	"github.com/sgl-project/sglang-omni/Voxt/internal/llm"
	"github.com/sgl-project/sglang-omni/Voxt/internal/local"
	"github.com/sgl-project/sglang-omni/Voxt/internal/session"
	"github.com/sgl-project/sglang-omni/Voxt/internal/settings"
	"github.com/sgl-project/sglang-omni/Voxt/internal/snippet"
)

type httpFeatureSnapshot struct {
	prefs   settings.Settings
	locale  string
	asrID   string
	asrOK   bool
	llmID   string
	llmOK   bool
	asrLang string
}

func (a *app) httpSnapshot(ctx context.Context, feature string) (httpFeatureSnapshot, error) {
	ch := make(chan httpFeatureSnapshot, 1)
	a.post(func() {
		loc := i18n.Locale()
		am, aok := a.featureModel(local.ASR, feature)
		if !aok && feature != hotkey.Transcribe {
			am, aok = a.featureModel(local.ASR, hotkey.Transcribe)
		}
		lm, lok := a.featureModel(local.LLM, feature)
		if !lok && feature != hotkey.Transcribe {
			lm, lok = a.featureModel(local.LLM, hotkey.Transcribe)
		}
		ch <- httpFeatureSnapshot{
			prefs:   a.prefs,
			locale:  loc,
			asrID:   am.ID,
			asrOK:   aok,
			llmID:   lm.ID,
			llmOK:   lok,
			asrLang: session.SpeechLang(a.prefs, loc),
		}
	})
	select {
	case snap := <-ch:
		return snap, nil
	case <-ctx.Done():
		return httpFeatureSnapshot{}, ctx.Err()
	}
}

func (a *app) httpRecognizePCM(ctx context.Context, snap httpFeatureSnapshot, pcm []byte, langHint string) (string, []fileasr.Segment, string, error) {
	if !snap.asrOK {
		return "", nil, "", httpNoModelErr("speech")
	}
	if langHint == "" {
		langHint = snap.asrLang
	}
	prov, _, err := a.local.ASR(ctx, snap.asrID)
	if err != nil {
		return "", nil, langHint, httpapi.NewError(http.StatusServiceUnavailable, "asr_open_failed", err.Error())
	}
	rec := func(ctx context.Context, chunk []byte) (string, error) {
		res, err := asr.Recognize(ctx, prov, chunk, langHint, nil, "", asr.Feed{})
		if err != nil {
			return "", err
		}
		return lang.RenderChineseScript(res.Text, langHint), nil
	}
	var segs []fileasr.Segment
	if err := fileasr.Run(ctx, bytes.NewReader(pcm), rec, func(s fileasr.Segment) error {
		segs = append(segs, s)
		return nil
	}); err != nil {
		return "", nil, langHint, err
	}
	var parts []string
	for _, s := range segs {
		if t := strings.TrimSpace(s.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " "), segs, langHint, nil
}

func (a *app) httpGlossary(ctx context.Context, prefs settings.Settings, useDict bool) ([]compose.Term, string) {
	if !useDict || !prefs.Dictionary.Enabled {
		return nil, ""
	}
	dictNotes := session.PromptDictionary(prefs)
	if !prefs.Dictionary.Glossary || a.lib == nil || a.lib.store == nil {
		return nil, dictNotes
	}
	stored, err := a.lib.store.Dictionary().List(ctx, "")
	if err != nil {
		return nil, dictNotes
	}
	terms := make([]compose.Term, 0, len(stored))
	for _, term := range stored {
		if term.Enabled {
			terms = append(terms, compose.Term{Term: term.Term, Aliases: term.Aliases})
		}
	}
	return terms, dictNotes
}

func (a *app) httpSnippets(ctx context.Context) []snippet.Snippet {
	if a.lib == nil || a.lib.store == nil {
		return nil
	}
	read := snippetsReader(a.lib.store.Documents())
	snips, err := read(ctx)
	if err != nil {
		return nil
	}
	return snips
}

func (a *app) httpTranscribe(ctx context.Context, req httpapi.TranscribeRequest) (httpapi.TranscribeResult, error) {
	start := time.Now()
	snap, err := a.httpSnapshot(ctx, hotkey.Transcribe)
	if err != nil {
		return httpapi.TranscribeResult{}, err
	}
	heard := strings.TrimSpace(req.Text)
	usedLang := strings.TrimSpace(req.Language)
	var segs []fileasr.Segment
	var asrModel string
	if len(req.PCM) > 0 {
		heard, segs, usedLang, err = a.httpRecognizePCM(ctx, snap, req.PCM, usedLang)
		if err != nil {
			return httpapi.TranscribeResult{}, err
		}
		asrModel = snap.asrID
	}
	res := httpapi.TranscribeResult{
		Text:       heard,
		Heard:      heard,
		Language:   usedLang,
		ASRModel:   asrModel,
		Segments:   segs,
		DurationMS: time.Since(start).Milliseconds(),
	}
	if !req.Enhance || heard == "" {
		return res, nil
	}
	if !snap.llmOK {
		// When audio was transcribed and no LLM is configured, return raw text
		// if Enhance wasn't on text-only input; for text-only enhance, fail clearly.
		if len(req.PCM) == 0 {
			return httpapi.TranscribeResult{}, httpNoModelErr("language")
		}
		return res, nil
	}
	chat, _, err := a.local.LLM(ctx, snap.llmID)
	if err != nil {
		return httpapi.TranscribeResult{}, httpapi.NewError(http.StatusServiceUnavailable, "llm_open_failed", err.Error())
	}
	snips := a.httpSnippets(ctx)
	if s, ok := snippet.Whole(heard, snips); ok {
		res.Text = snippet.Alone(s.Text)
		res.Enhanced = true
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}
	markedText, marked := snippet.Mark(heard, snips)
	glossary, dictNotes := a.httpGlossary(ctx, snap.prefs, req.UseDictionary)
	feature := snap.prefs.Features.Transcribe
	out, err := compose.Build(compose.Input{
		Task:           compose.Transcribe,
		PieceWords:     snap.prefs.Tuning.Clean.PartWords,
		Cleanup:        feature.Cleanup,
		Structure:      feature.Structure,
		TaskPrompt:     feature.Prompt,
		MainLanguage:   session.MainLanguage(snap.prefs, snap.locale),
		OtherLanguages: snap.prefs.General.OtherLanguages,
		Text:           markedText,
		Snippets:       len(marked) > 0,
		Glossary:       glossary,
		Dictionary:     dictNotes,
	})
	if err != nil {
		return httpapi.TranscribeResult{}, err
	}
	resp, err := chat.Chat(ctx, llm.Request{
		Skill:      llm.SkillTranscribeEnhance,
		Messages:   composeToLLMMessages(out),
		InputChars: utf8.RuneCountInString(markedText),
	})
	if err != nil {
		return httpapi.TranscribeResult{}, err
	}
	cleaned := compose.CleanOutput(resp.Text, markedText, out.Custom())
	if len(marked) > 0 {
		cleaned = snippet.Restore(cleaned, marked, marked)
	}
	res.Text = strings.TrimSpace(cleaned)
	res.Enhanced = true
	res.LLMModel = snap.llmID
	res.Profile = out.Profile()
	res.DurationMS = time.Since(start).Milliseconds()
	return res, nil
}

func (a *app) httpTranslate(ctx context.Context, req httpapi.TranslateRequest) (httpapi.TranslateResult, error) {
	start := time.Now()
	snap, err := a.httpSnapshot(ctx, hotkey.Translate)
	if err != nil {
		return httpapi.TranslateResult{}, err
	}
	if !snap.llmOK {
		return httpapi.TranslateResult{}, httpNoModelErr("language")
	}
	var (
		heard    string
		segs     []fileasr.Segment
		asrModel string
		selected = len(req.PCM) == 0
	)
	source := strings.TrimSpace(req.Text)
	if len(req.PCM) > 0 {
		heard, segs, _, err = a.httpRecognizePCM(ctx, snap, req.PCM, strings.TrimSpace(req.Language))
		if err != nil {
			return httpapi.TranslateResult{}, err
		}
		asrModel = snap.asrID
		if source == "" {
			source = heard
		}
	}
	if source == "" {
		return httpapi.TranslateResult{}, httpapi.NewError(http.StatusBadRequest, "empty_input", "no speech or text to translate")
	}
	mainLang := session.MainLanguage(snap.prefs, snap.locale)
	target := strings.TrimSpace(req.TargetLanguage)
	if target == "" {
		target = snap.prefs.Features.Translate.Target
	}
	target = compose.TranslateInto(target, mainLang, source)

	chat, _, err := a.local.LLM(ctx, snap.llmID)
	if err != nil {
		return httpapi.TranslateResult{}, httpapi.NewError(http.StatusServiceUnavailable, "llm_open_failed", err.Error())
	}
	glossary, dictNotes := a.httpGlossary(ctx, snap.prefs, req.UseDictionary)
	f := snap.prefs.Features.Translate
	in := compose.Input{
		Task:           compose.Translate,
		TaskPrompt:     f.Prompt,
		TargetLanguage: target,
		MainLanguage:   mainLang,
		OtherLanguages: snap.prefs.General.OtherLanguages,
		Glossary:       glossary,
		Dictionary:     dictNotes,
		Text:           source,
		Selected:       selected,
		Cleanup:        !selected && f.Cleanup,
	}
	if strings.TrimSpace(req.TargetLanguage) == "" {
		in.BackLanguage = mainLang
	}
	out, err := compose.Build(in)
	if err != nil {
		return httpapi.TranslateResult{}, err
	}
	resp, err := chat.Chat(ctx, llm.Request{
		Skill:      llm.SkillTranslateText,
		Messages:   composeToLLMMessages(out),
		InputChars: utf8.RuneCountInString(source),
	})
	if err != nil {
		return httpapi.TranslateResult{}, err
	}
	translated := strings.TrimSpace(compose.CleanWithInputs(resp.Text, []string{source}, source))
	return httpapi.TranslateResult{
		Text:           translated,
		Heard:          heard,
		SourceText:     source,
		TargetLanguage: target,
		DurationMS:     time.Since(start).Milliseconds(),
		ASRModel:       asrModel,
		LLMModel:       snap.llmID,
		Profile:        out.Profile(),
		Segments:       segs,
	}, nil
}

func (a *app) httpRewrite(ctx context.Context, req httpapi.RewriteRequest) (httpapi.RewriteResult, error) {
	start := time.Now()
	snap, err := a.httpSnapshot(ctx, hotkey.Rewrite)
	if err != nil {
		return httpapi.RewriteResult{}, err
	}
	if !snap.llmOK {
		return httpapi.RewriteResult{}, httpNoModelErr("language")
	}
	instruction := strings.TrimSpace(req.Instruction)
	var asrModel string
	if len(req.PCM) > 0 {
		spoken, _, _, err := a.httpRecognizePCM(ctx, snap, req.PCM, strings.TrimSpace(req.Language))
		if err != nil {
			return httpapi.RewriteResult{}, err
		}
		asrModel = snap.asrID
		if instruction == "" {
			instruction = spoken
		} else if spoken != "" {
			instruction = instruction + "\n" + spoken
		}
	}
	if instruction == "" {
		return httpapi.RewriteResult{}, httpapi.NewError(http.StatusBadRequest, "missing_instruction", "no rewrite instruction was provided or recognised")
	}
	source := strings.TrimSpace(req.Selection)
	typed := strings.TrimSpace(req.Text)
	if source == "" {
		source, typed = typed, ""
	}
	chat, _, err := a.local.LLM(ctx, snap.llmID)
	if err != nil {
		return httpapi.RewriteResult{}, httpapi.NewError(http.StatusServiceUnavailable, "llm_open_failed", err.Error())
	}
	glossary, dictNotes := a.httpGlossary(ctx, snap.prefs, req.UseDictionary)
	f := snap.prefs.Features.Rewrite
	in := compose.Input{
		Task:           compose.Rewrite,
		TaskPrompt:     f.Prompt,
		Cleanup:        f.Cleanup,
		MainLanguage:   session.MainLanguage(snap.prefs, snap.locale),
		OtherLanguages: snap.prefs.General.OtherLanguages,
		Glossary:       glossary,
		Dictionary:     dictNotes,
		Instruction:    instruction,
		Text:           source,
		Typed:          typed,
		Answer:         source == "",
	}
	out, err := compose.Build(in)
	if err != nil {
		return httpapi.RewriteResult{}, err
	}
	llmReq := llm.Request{
		Skill:      llm.SkillRewrite,
		Messages:   composeToLLMMessages(out),
		InputChars: utf8.RuneCountInString(source + typed + instruction),
	}
	if in.Answer {
		s := llm.Object(map[string]*llm.Schema{"title": llm.String(), "content": llm.String()}, "title", "content")
		s.Name = "answer"
		llmReq.Format, llmReq.Schema = llm.FormatJSON, s
	}
	resp, err := chat.Chat(ctx, llmReq)
	if err != nil {
		return httpapi.RewriteResult{}, err
	}
	inputs := []string{source + "\n" + typed + "\n" + instruction}
	quoteSource := cmp.Or(source, instruction)
	var title, content string
	if in.Answer {
		if ans, ok := compose.ParseAnswer(resp.Text, inputs...); ok {
			title, content = ans.Title, ans.Content
		} else {
			content = compose.CleanRewrite(strings.TrimSpace(strings.Trim(strings.TrimSpace(resp.Text), "`")), inputs, false, quoteSource)
		}
	} else {
		content = compose.CleanRewrite(resp.Text, inputs, false, quoteSource)
	}
	return httpapi.RewriteResult{
		Title:       strings.TrimSpace(title),
		Text:        strings.TrimSpace(content),
		Instruction: instruction,
		DurationMS:  time.Since(start).Milliseconds(),
		ASRModel:    asrModel,
		LLMModel:    snap.llmID,
		Profile:     out.Profile(),
	}, nil
}

func composeToLLMMessages(out compose.Output) []llm.Message {
	src := out.Messages()
	msgs := make([]llm.Message, 0, len(src))
	for _, m := range src {
		msgs = append(msgs, llm.Message{Role: llm.Role(m.Role), Content: m.Content})
	}
	return msgs
}
