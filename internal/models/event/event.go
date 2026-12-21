// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package event names the types of the live event stream.
package event

// Event types. The set is closed so the console can switch on it.
const (
	TypeEmailQueued      = "email.queued"
	TypeEmailSent        = "email.sent"
	TypeEmailFailed      = "email.failed"
	TypeInboundReceived  = "email.inbound.received"
	TypeNotification     = "notification.created"
	TypeCampaignProgress = "campaign.progress"
)
