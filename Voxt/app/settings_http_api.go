package main

// Settings → Privacy's HTTP API section: opt-in built-in network endpoint
// (docs/http-api.md), configured and toggled live inside the app.

import (
	"github.com/egoist/mygo/ui"
	"github.com/sgl-project/sglang-omni/Voxt/internal/i18n"
)

func httpAPISection(c *ui.Context, state *httpAPIViewState, actions httpAPIActions, local *settingsPrivacyLocalUI) {
	t := c.Theme()
	sectionTitle(c, i18n.T("HTTP API"))

	settingRow(c, "priv-http-api", i18n.T("Enable HTTP API"), i18n.T("Expose Voxt's transcription, translation, rewrite, dictionary and history endpoints over HTTP (OpenAI-compatible). Off by default."), func() {
		if ui.Switch(c.Key("priv-http-api"), &local.httpAPIEnabled).Label(i18n.T("Allow network calls")).Disabled(state.EnvOverride).Changed() {
			actions.setHTTPAPIEnabled(local.httpAPIEnabled)
		}
	})

	settingRow(c, "priv-http-listen", i18n.T("Listen address"), i18n.T("Use 127.0.0.1:18765 for this machine only, or 0.0.0.0:18765 for LAN access (requires an API token)."), func() {
		in := ui.TextInput(c.Key("priv-http-listen"), &local.httpAPIListen).
			Label(i18n.T("Listen address")).
			Placeholder(state.DefaultAddr).
			Font("monospace").
			Width(px(t, 220)).
			Disabled(state.EnvOverride)
		if in.Submitted() {
			actions.saveHTTPAPIConfig(local.httpAPIListen, local.httpAPIToken)
		}
	})

	settingRow(c, "priv-http-token", i18n.T("API token"), i18n.T("Sent as Authorization: Bearer <token> or X-API-Key. Required when listening on a non-loopback address."), func() {
		ui.Row(c).Gap(px(t, sp1)).AlignItems(ui.Center).Children(func() {
			in := ui.TextInput(c.Key("priv-http-token"), &local.httpAPIToken).
				Label(i18n.T("API token")).
				Placeholder(i18n.T("Optional for localhost; required for LAN")).
				Font("monospace").
				Width(px(t, 220)).
				Disabled(state.EnvOverride)
			if in.Submitted() {
				actions.saveHTTPAPIConfig(local.httpAPIListen, local.httpAPIToken)
			}
			if ui.Button(c.Key("priv-http-gen"), i18n.T("Generate")).Disabled(state.EnvOverride).Clicked() {
				actions.generateHTTPAPIToken()
			}
			if ghostButton(c.Key("priv-http-copy-tok"), i18n.T("Copy")).Disabled(local.httpAPIToken == "").Clicked() {
				actions.copyHTTPAPIToken()
			}
		})
	})

	statusDesc := state.StatusText
	if state.ErrorText != "" {
		statusDesc = state.StatusText + ": " + state.ErrorText
	}
	settingRowNote(c, "priv-http-status", i18n.T("Server status"), statusDesc, func() {
		if !state.EnvOverride {
			if primaryButton(c.Key("priv-http-apply"), i18n.T("Save")).Clicked() {
				actions.saveHTTPAPIConfig(local.httpAPIListen, local.httpAPIToken)
			}
		}
		if state.CurlExample != "" {
			if ghostButton(c.Key("priv-http-copy-curl"), i18n.T("Copy curl")).Clicked() {
				actions.copyHTTPAPICurl()
			}
		}
	})

	settingRow(c, "priv-http-agent-prompt", i18n.T("Coding agent prompt"), i18n.T("Copy a ready-to-paste prompt so your coding agent knows how to call this HTTP API with your current address and token."), func() {
		if ghostButton(c.Key("priv-http-copy-prompt"), i18n.T("Copy agent prompt")).Disabled(state.AgentPrompt == "").Clicked() {
			actions.copyHTTPAPIAgentPrompt()
		}
	})

	if state.ShowLastRequest {
		settingRowNote(c, "priv-http-last-req", i18n.T("Last request"), state.LastRequest, func() {
			if ui.Button(c.Key("priv-http-req-log"), i18n.T("Request log…")).Clicked() {
				local.httpAPILogOpen = true
			}
		})
	}

	httpAPIDialogs(c, state, actions, local)
}

func httpAPIDialogs(c *ui.Context, state *httpAPIViewState, actions httpAPIActions, local *settingsPrivacyLocalUI) {
	if local.httpAPILogOpen {
		dialogFrame(c, "priv-http-requests", &local.httpAPILogOpen, i18n.T("HTTP API request log"), i18n.T("Recent network requests to Voxt's HTTP API. No audio or text is kept here."), 540, func() {
			if len(state.RequestLines) == 0 {
				caption(c, i18n.T("No requests yet"))
			}
			for _, line := range state.RequestLines {
				caption(c, line)
			}
		}, func() {
			if ghostButton(c.Key("priv-http-requests-clear"), i18n.T("Clear")).Disabled(len(state.RequestLines) == 0).Clicked() {
				actions.clearHTTPAPIRequests()
			}
			ui.Spacer(c)
			if primaryButton(c.Key("priv-http-requests-done"), i18n.T("Done")).Clicked() {
				local.httpAPILogOpen = false
			}
		})
	}
}
