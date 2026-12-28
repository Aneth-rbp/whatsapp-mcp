package main

import (
	"encoding/json"
	"fmt"
	"net/http"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// GroupMember carries every identifier of a participant; JID is the one to mention.
type GroupMember struct {
	JID   string `json:"jid"`
	Phone string `json:"phone,omitempty"`
	LID   string `json:"lid,omitempty"`
}

type GroupMembersResponse struct {
	Success bool          `json:"success"`
	Message string        `json:"message,omitempty"`
	Members []GroupMember `json:"members,omitempty"`
}

// buildTextMessage returns a plain message, or one that notifies the mentioned JIDs.
// WhatsApp only renders a mention if the text also contains "@<user part of the JID>".
func buildTextMessage(text string, mentions []string) (*waProto.Message, error) {
	if len(mentions) == 0 {
		return &waProto.Message{Conversation: proto.String(text)}, nil
	}
	for _, mention := range mentions {
		jid, err := types.ParseJID(mention)
		if err != nil || jid.User == "" || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
			return nil, fmt.Errorf("invalid mention")
		}
	}
	return &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{
		Text:        proto.String(text),
		ContextInfo: &waProto.ContextInfo{MentionedJID: mentions},
	}}, nil
}

func groupMembers(participants []types.GroupParticipant) []GroupMember {
	members := make([]GroupMember, 0, len(participants))
	for _, p := range participants {
		member := GroupMember{JID: p.JID.ToNonAD().String()}
		if !p.PhoneNumber.IsEmpty() {
			member.Phone = p.PhoneNumber.ToNonAD().String()
		}
		if !p.LID.IsEmpty() {
			member.LID = p.LID.ToNonAD().String()
		}
		members = append(members, member)
	}
	return members
}

func handleGroupMembers(client *whatsmeow.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatJID string `json:"chat_jid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		jid, err := types.ParseJID(req.ChatJID)
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "chat_jid must be a group", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		info, err := client.GetGroupInfo(r.Context(), jid)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(GroupMembersResponse{Message: "Failed to get group members"})
			return
		}
		json.NewEncoder(w).Encode(GroupMembersResponse{Success: true, Members: groupMembers(info.Participants)})
	}
}
