package main

import (
	"fmt"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
)

const maxListed = 20 // Contacts or poll options described in one message

// describeSpecial turns messages that have no text of their own, such as
// locations and polls, into a kind and a description.
func describeSpecial(msg *waProto.Message) (kind, description string) {
	switch {
	case msg.GetLocationMessage() != nil:
		l := msg.GetLocationMessage()
		return "location", describeLocation(l, l.GetComment())
	case msg.GetLiveLocationMessage() != nil:
		l := msg.GetLiveLocationMessage()
		return "live location", joinParts(", ", l.GetCaption(), coordinates(l.GetDegreesLatitude(), l.GetDegreesLongitude()))
	case msg.GetContactMessage() != nil:
		return "contact", describeContact(msg.GetContactMessage())
	case msg.GetContactsArrayMessage() != nil:
		contacts := msg.GetContactsArrayMessage().GetContacts()
		var parts []string
		for _, contact := range contacts[:min(len(contacts), maxListed)] {
			parts = append(parts, describeContact(contact))
		}
		if extra := len(contacts) - maxListed; extra > 0 {
			parts = append(parts, fmt.Sprintf("and %d more", extra))
		}
		return "contacts", strings.Join(parts, "; ")
	case msg.GetEventMessage() != nil:
		return "event", describeEvent(msg.GetEventMessage())
	}
	if poll := pollOf(msg); poll != nil {
		options := poll.GetOptions()
		var names []string
		for _, option := range options[:min(len(options), maxListed)] {
			names = append(names, option.GetOptionName())
		}
		return "poll", joinParts(" Options: ", poll.GetName(), strings.Join(names, "; "))
	}
	return "", ""
}

// pollOf finds a poll under any of the names WhatsApp has given it.
func pollOf(msg *waProto.Message) *waE2E.PollCreationMessage {
	if wrapped := msg.GetPollCreationMessageV4().GetMessage(); wrapped != nil {
		msg = wrapped
	}
	for _, poll := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(), msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(), msg.GetPollCreationMessageV6(),
	} {
		if poll != nil {
			return poll
		}
	}
	return nil
}

func describeLocation(l *waE2E.LocationMessage, comment string) string {
	return joinParts(", ", comment, l.GetName(), l.GetAddress(), coordinates(l.GetDegreesLatitude(), l.GetDegreesLongitude()))
}

func coordinates(latitude, longitude float64) string {
	if latitude == 0 && longitude == 0 {
		return ""
	}
	return fmt.Sprintf("%.6f,%.6f", latitude, longitude)
}

// describeContact gives a shared contact's name and phone numbers.
func describeContact(contact *waE2E.ContactMessage) string {
	var numbers []string
	for _, line := range strings.Split(contact.GetVcard(), "\n") {
		// For example "item1.TEL;waid=15550000002:+1 555 000 0002"
		property, value, found := strings.Cut(strings.TrimSpace(line), ":")
		property, _, _ = strings.Cut(strings.ToUpper(property), ";")
		if i := strings.LastIndex(property, "."); i >= 0 {
			property = property[i+1:]
		}
		if found && property == "TEL" && len(numbers) < maxListed {
			numbers = append(numbers, strings.TrimPrefix(value, "tel:"))
		}
	}
	return joinParts(": ", contact.GetDisplayName(), strings.Join(numbers, ", "))
}

func describeEvent(event *waE2E.EventMessage) string {
	parts := []string{event.GetName()}
	if event.GetStartTime() > 0 {
		parts = append(parts, time.Unix(event.GetStartTime(), 0).Format("Mon 2 Jan 2006 15:04"))
	}
	if event.GetLocation() != nil {
		parts = append(parts, describeLocation(event.GetLocation(), ""))
	}
	parts = append(parts, event.GetDescription())
	if event.GetIsCanceled() {
		parts = append(parts, "cancelled")
	}
	return joinParts(", ", parts...)
}

// joinParts joins the parts that aren't empty.
func joinParts(separator string, parts ...string) string {
	var used []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			used = append(used, part)
		}
	}
	return strings.Join(used, separator)
}
