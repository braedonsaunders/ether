package frontend

import "github.com/braedonsaunders/ether/internal/appprefs"

// AppSettingsDocument is one viewer's app settings.
type AppSettingsDocument = appprefs.Document

// AppSettingsInvalid is a settings change that breaks a rule.
type AppSettingsInvalid = appprefs.Invalid

// StreamingQualityBitrate is a streaming quality's limit in bits per second;
// 0 is no limit.
func StreamingQualityBitrate(quality string) int { return appprefs.Bitrate(quality) }
