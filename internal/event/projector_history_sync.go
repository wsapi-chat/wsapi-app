package event

import (
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	waTypes "go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
)

// ProjectHistorySync converts a whatsmeow HistorySync event into a publishable event.
// Only ON_DEMAND syncs produce a message_history_sync event with parsed messages.
// When the phone answers with no messages at all, the chat has nothing older than
// the anchor: the event is still published, with an empty messages array, so the
// caller knows to stop paginating. It is not published if the phone says that it
// still has older messages to send.
// All other sync types are discarded. The initial_sync_finished event is handled
// separately by the instance manager after history sync caching completes.
func ProjectHistorySync(evt *waEvents.HistorySync, pctx *ProjectorContext) (string, any, bool) {
	if evt == nil || evt.Data == nil || evt.Data.SyncType == nil {
		return TypeMessageHistorySync, nil, false
	}

	// Only process ON_DEMAND history syncs for message projection.
	if *evt.Data.SyncType != waHistorySync.HistorySync_ON_DEMAND {
		return TypeMessageHistorySync, nil, false
	}

	var messages []MessageEvent
	rawCount := 0
	var requestedChat waTypes.JID
	var moreOnPhone *waHistorySync.Conversation_EndOfHistoryTransferType

	for _, conv := range evt.Data.Conversations {
		if conv == nil {
			continue
		}

		convMessages := conv.GetMessages()
		rawCount += len(convMessages)
		if moreMessagesOnPhone(conv) {
			moreOnPhone = conv.EndOfHistoryTransferType
		}

		chatJID, err := waTypes.ParseJID(conv.GetID())
		if err != nil {
			continue
		}

		if requestedChat.IsEmpty() {
			requestedChat = chatJID
		}

		for _, msg := range convMessages {
			waMsg, err := pctx.Client.ParseWebMessage(chatJID, msg.GetMessage())
			if err != nil {
				continue
			}

			_, data, publish := ProjectMessage(waMsg, pctx)
			if !publish {
				continue
			}

			msgEvt, ok := data.(MessageEvent)
			if !ok {
				continue
			}

			// Skip unknown type messages
			if msgEvt.Type == "unknown" {
				continue
			}

			messages = append(messages, msgEvt)
		}
	}

	if rawCount == 0 {
		if moreOnPhone != nil {
			if pctx != nil && pctx.Logger != nil {
				pctx.Logger.Warn("empty on-demand history answer not published: the phone has older messages",
					"transferType", moreOnPhone.String())
			}
			return TypeMessageHistorySync, nil, false
		}
		// End of history: the phone has nothing older than the anchor.
		data := HistorySyncEvent{Messages: []MessageEvent{}}
		if !requestedChat.IsEmpty() {
			data.ChatID = projectChatID(requestedChat, pctx)
		}
		return TypeMessageHistorySync, data, true
	}

	// The phone sent messages but none could be projected (e.g. all protocol or
	// unknown types). An empty event here would wrongly signal end of history.
	if len(messages) == 0 {
		return TypeMessageHistorySync, nil, false
	}

	// Set ChatID from the first message when all messages share the same chat
	// (typical for ON_DEMAND syncs which target a single conversation).
	chatID := ""
	if len(messages) > 0 {
		chatID = messages[0].ChatID
		for _, m := range messages[1:] {
			if m.ChatID != chatID {
				chatID = ""
				break
			}
		}
	}

	data := HistorySyncEvent{
		ChatID:   chatID,
		Messages: messages,
	}

	return TypeMessageHistorySync, data, true
}

// moreMessagesOnPhone reports whether the phone says that it still has older
// messages of the chat that can be requested. The value for "more messages, but
// no access" is left out: no request can bring those, so for the caller the
// history ends there. The field is optional, and its zero value is a real one.
func moreMessagesOnPhone(conv *waHistorySync.Conversation) bool {
	if conv.EndOfHistoryTransferType == nil {
		return false
	}
	switch conv.GetEndOfHistoryTransferType() {
	case waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY,
		waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_BUT_MORE_MSG_REMAIN_ON_PRIMARY:
		return true
	}
	return false
}
