package connectsvc

import (
	"strings"
	"testing"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/store"
)

func TestTelegramInlineMapping(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inline   *v1.TelegramInlineSettings
		preserve bool
		want     store.TelegramInlineSettings
	}{
		{name: "legacy", preserve: true},
		{name: "reset", inline: &v1.TelegramInlineSettings{}},
		{
			name:   "enabled with defaults",
			inline: &v1.TelegramInlineSettings{Enabled: true},
			want:   store.TelegramInlineSettings{Enabled: true},
		},
		{
			name:   "disabled with custom settings",
			inline: &v1.TelegramInlineSettings{ModelId: " model ", Instruction: " Кратко.\nПо-русски. "},
			want:   store.TelegramInlineSettings{ModelID: "model", Instruction: "Кратко.\nПо-русски."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bot, err := telegramBotFromProto(&v1.SaveTelegramBotRequest{Bot: &v1.TelegramBot{Id: "bot", Inline: tc.inline}})
			if err != nil {
				t.Fatal(err)
			}
			if bot.PreserveInline != tc.preserve || bot.Inline != tc.want {
				t.Fatalf("preserve=%v, inline=%+v", bot.PreserveInline, bot.Inline)
			}
			got := telegramBotToProto(bot).Inline
			if got == nil || got.Enabled != tc.want.Enabled || got.ModelId != tc.want.ModelID || got.Instruction != tc.want.Instruction {
				t.Fatalf("inline response: %v", got)
			}
		})
	}
}

func TestTelegramInlineValidation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		modelID     string
		instruction string
		wantErr     bool
	}{
		{name: "limits", modelID: strings.Repeat("a", 128), instruction: strings.Repeat("я", 2000)},
		{name: "long model ID", modelID: strings.Repeat("a", 129), wantErr: true},
		{name: "control character", modelID: "model\nother", wantErr: true},
		{name: "long instruction", instruction: strings.Repeat("я", 2001), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inline := &v1.TelegramInlineSettings{Enabled: true, ModelId: tc.modelID, Instruction: tc.instruction}
			_, err := telegramBotFromProto(&v1.SaveTelegramBotRequest{Bot: &v1.TelegramBot{Inline: inline}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}
