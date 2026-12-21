package handlers

import (
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/cmd/types"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/telegram"
)

func finishAGYLaunch(bs *types.BotState, bot *telegram.Client, chatID int64, state *LaunchState, target injector.TmuxTarget, paneID string) {
	defer DeleteLaunchState(state.UUID)
	bs.LaunchPending.Delete(stores.MessageKey(state.ChatID, state.MsgID))
	err := helpers.WaitAGYReady(target, state.WorkDir, "", true)
	if err == nil {
		var id string
		id, err = helpers.RegisterAGYPane(bs.SessionState, target)
		if err == nil && state.AgentName != "" {
			bs.SessionState.SetName(id, state.AgentName)
		}
	}
	msg := "Antigravity is ready."
	if err != nil {
		msg = "❌ " + markdown.EscapeHTML(err.Error())
	}
	msg += "\n📟 " + paneID
	helpers.RetrySend(bot, chatID, msg, launchSendOpts(state))
	return
}
