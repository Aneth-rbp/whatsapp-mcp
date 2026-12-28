package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestBuildTextMessageWithoutMentionsIsPlain(t *testing.T) {
	msg, err := buildTextMessage("hola", nil)
	if err != nil || msg.GetConversation() != "hola" || msg.ExtendedTextMessage != nil {
		t.Fatalf("got %v, %v", msg, err)
	}
}

func TestBuildTextMessageCarriesMentions(t *testing.T) {
	mentions := []string{"800000001@lid", "900000002@s.whatsapp.net"}
	msg, err := buildTextMessage("@800000001 y @900000002", mentions)
	if err != nil {
		t.Fatal(err)
	}
	extended := msg.GetExtendedTextMessage()
	if extended.GetText() != "@800000001 y @900000002" || !reflect.DeepEqual(extended.GetContextInfo().GetMentionedJID(), mentions) {
		t.Fatalf("got %v", msg)
	}
}

func TestBuildTextMessageRejectsWhatIsNotAPerson(t *testing.T) {
	for _, mention := range []string{"", "Beto", "120000000001@g.us", "@lid"} {
		if _, err := buildTextMessage("hola", []string{mention}); err == nil {
			t.Errorf("%q was accepted", mention)
		}
	}
}

func TestGroupMembersKeepsEveryIdentifier(t *testing.T) {
	lid := types.NewJID("800000001", types.HiddenUserServer)
	phone := types.NewJID("900000001", types.DefaultUserServer)
	got := groupMembers([]types.GroupParticipant{{JID: lid, LID: lid, PhoneNumber: phone}, {JID: phone}})
	want := []GroupMember{
		{JID: "800000001@lid", Phone: "900000001@s.whatsapp.net", LID: "800000001@lid"},
		{JID: "900000001@s.whatsapp.net"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestGroupMembersEndpointOnlyAcceptsGroups(t *testing.T) {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/group-members", strings.NewReader(`{"chat_jid":"900000001@s.whatsapp.net"}`))
	handleGroupMembers(nil)(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("got %d", recorder.Code)
	}
}
