package main

// The preview switch. Everything here is proven only against a fake built from
// Dojo's published documentation, so it is OFF until a sandbox test. One
// setting, default "false", hidden on the settings screen (its show_when is
// never met): turning it on for a shop is a setting write, no new release.
//
// Off: machines come only from Dojo's list (no typed TID), a hold is declined
// hold_not_supported, the signature question is not shown (Dojo decides after
// 80 s by itself), no slip text, no tip screen is asked for, and receipt
// answers not_enabled without a call. How a payment, a cancel, a status
// question or a refund is settled does not depend on it, nor does the capture
// or release of a hold that was placed while it was on.

const (
	previewSetting = "dojo_capabilities_preview"
	tipsSetting    = "dojo_tips_on_machine"
)

type options struct {
	manualTID, receipts, signature, holds, cardRefunds bool
	machineTips                                        bool // preview AND the shop's own choice
}

func optionsFrom(get func(string) string) options {
	if get(previewSetting) != "true" {
		return options{}
	}
	return options{manualTID: true, receipts: true, signature: true, holds: true, cardRefunds: true,
		machineTips: get(tipsSetting) == "true"}
}

func notEnabled() []byte { return []byte(`{"ok":false,"error":"not_enabled"}`) }
