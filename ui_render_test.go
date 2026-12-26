// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/PalWorks/whatscli/config"
	"github.com/PalWorks/whatscli/messages"
	"github.com/rivo/tview"
)

func TestFormatRelativeTime_Zero(t *testing.T) {
	got := formatRelativeTime(0)
	if got != "" {
		t.Errorf("expected empty string for timestamp 0, got %q", got)
	}
}

func TestFormatRelativeTime_Negative(t *testing.T) {
	got := formatRelativeTime(-100)
	if got != "" {
		t.Errorf("expected empty string for negative timestamp, got %q", got)
	}
}

func TestFormatRelativeTime_Future(t *testing.T) {
	future := time.Now().Add(10 * time.Minute).Unix()
	got := formatRelativeTime(future)
	if got != "just now" {
		t.Errorf("expected 'just now' for future timestamp, got %q", got)
	}
}

func TestFormatRelativeTime_JustNow(t *testing.T) {
	ts := time.Now().Add(-30 * time.Second).Unix()
	got := formatRelativeTime(ts)
	if got != "just now" {
		t.Errorf("expected 'just now', got %q", got)
	}
}

func TestFormatRelativeTime_Minutes(t *testing.T) {
	ts := time.Now().Add(-15 * time.Minute).Unix()
	got := formatRelativeTime(ts)
	if got != "15m" {
		t.Errorf("expected '15m', got %q", got)
	}
}

func TestFormatRelativeTime_Hours(t *testing.T) {
	// Use a timestamp a few hours ago that's still on the same calendar day.
	// To ensure same-day, we pick 2 hours ago only if it won't cross midnight.
	now := time.Now()
	if now.Hour() < 3 {
		t.Skip("skipping hours test near midnight to avoid calendar-day boundary")
	}
	ts := now.Add(-2 * time.Hour).Unix()
	got := formatRelativeTime(ts)
	if got != "2h" {
		t.Errorf("expected '2h', got %q", got)
	}
}

func TestFormatRelativeTime_Yesterday(t *testing.T) {
	ts := time.Now().Add(-36 * time.Hour).Unix()
	got := formatRelativeTime(ts)
	if got != "Yesterday" {
		t.Errorf("expected 'Yesterday', got %q", got)
	}
}

func TestFormatRelativeTime_Weekday(t *testing.T) {
	ts := time.Now().Add(-4 * 24 * time.Hour).Unix()
	got := formatRelativeTime(ts)
	expected := time.Unix(ts, 0).Weekday().String()[:3]
	if got != expected {
		t.Errorf("expected weekday %q, got %q", expected, got)
	}
}

func TestFormatRelativeTime_OlderSameYear(t *testing.T) {
	now := time.Now()
	// Pick a date at least 10 days ago in the same year.
	// Skip if we're in early January and 10 days ago crosses into last year.
	target := now.AddDate(0, 0, -10)
	if target.Year() != now.Year() {
		t.Skip("skipping same-year test near year boundary")
	}
	ts := target.Unix()
	got := formatRelativeTime(ts)
	expected := target.Format("Jan 02")
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestFormatRelativeTime_DifferentYear(t *testing.T) {
	target := time.Now().AddDate(-1, 0, 0)
	ts := target.Unix()
	got := formatRelativeTime(ts)
	expected := target.Format("Jan '06")
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestGetTextMessageString(t *testing.T) {
	ts := uint64(time.Date(2026, 12, 26, 10, 0, 27, 0, time.Local).Unix())
	colorMe := config.Config.Colors.ChatMe
	colorContact := config.Config.Colors.ChatContact
	colorFwd := config.Config.Colors.ForwardedText

	tests := []struct {
		name      string
		msg       messages.Message
		paneWidth int
		want      string
	}{
		{
			name: "contact message header on its own line (no width)",
			msg: messages.Message{
				Id:           "msg1",
				ContactShort: "Farhan",
				Timestamp:    ts,
				Text:         "Tes tes satu dua\ntiga empat lima\nenam",
			},
			paneWidth: 0,
			want:      `["msg1"][-::d]26/12 10:00 [` + colorContact + `::b]Farhan:[-::-]` + "\nTes tes satu dua\ntiga empat lima\nenam" + `[""]`,
		},
		{
			name: "own message fallback when paneWidth is 0",
			msg: messages.Message{
				Id:        "msg2",
				FromMe:    true,
				Timestamp: ts,
				Text:      "Siap, segera diproses.",
			},
			paneWidth: 0,
			want:      `["msg2"][-::d]26/12 10:00 [` + colorMe + `::b]Me:[-::-]` + "\nSiap, segera diproses." + `[""]`,
		},
		{
			name: "forwarded contact message colors body lines only",
			msg: messages.Message{
				Id:           "msg3",
				ContactShort: "Farhan",
				Timestamp:    ts,
				Forwarded:    true,
				Text:         "Pesan teruskan",
			},
			paneWidth: 0,
			want:      `["msg3"][-::d]26/12 10:00 [` + colorContact + `::b]Farhan:[-::-]` + "\n[" + colorFwd + "]Pesan teruskan[-]" + `[""]`,
		},
		{
			name: "escapes tview tags in sender and body",
			msg: messages.Message{
				Id:           "msg4",
				ContactShort: "[Admin]",
				Timestamp:    ts,
				Text:         "cek [red]teks[-]",
			},
			paneWidth: 0,
			want:      `["msg4"][-::d]26/12 10:00 [` + colorContact + `::b][Admin[]:[-::-]` + "\ncek [red[]teks[-[]" + `[""]`,
		},
		{
			name: "own short message aligns right with spaces outside region",
			msg: messages.Message{
				Id:        "msg5",
				FromMe:    true,
				Timestamp: ts,
				Text:      "Oke",
			},
			// paneWidth=50 -> usable=49; header "26/12 10:00 Me:" is 15 cols (pad 34); "Oke" is 3 cols (pad 46).
			paneWidth: 50,
			want: strings.Repeat(" ", 34) + `["msg5"][-::d]26/12 10:00 [` + colorMe + `::b]Me:[-::-][""]` + "\n" +
				strings.Repeat(" ", 46) + `["msg5"]Oke[""]`,
		},
		{
			name: "own multi-line message left-aligns inside right block",
			msg: messages.Message{
				Id:        "msg6",
				FromMe:    true,
				Timestamp: ts,
				Text:      "Siap sedang dicek\nMohon tunggu",
			},
			// paneWidth=50 -> usable=49; header pad=34; blockW=len("Siap sedang dicek")=17 (pad 32).
			paneWidth: 50,
			want: strings.Repeat(" ", 34) + `["msg6"][-::d]26/12 10:00 [` + colorMe + `::b]Me:[-::-][""]` + "\n" +
				strings.Repeat(" ", 32) + `["msg6"]Siap sedang dicek[""]` + "\n" +
				strings.Repeat(" ", 32) + `["msg6"]Mohon tunggu[""]`,
		},
		{
			name: "own forwarded message keeps blank lines clean",
			msg: messages.Message{
				Id:        "msg7",
				FromMe:    true,
				Timestamp: ts,
				Forwarded: true,
				Text:      "Baris satu\n\nBaris dua",
			},
			// paneWidth=50 -> usable=49; header pad=34; blockW=len("Baris satu")=10 (pad 39).
			paneWidth: 50,
			want: strings.Repeat(" ", 34) + `["msg7"][-::d]26/12 10:00 [` + colorMe + `::b]Me:[-::-][""]` + "\n" +
				strings.Repeat(" ", 39) + `["msg7"][` + colorFwd + `]Baris satu[-][""]` + "\n" +
				"\n" +
				strings.Repeat(" ", 39) + `["msg7"][` + colorFwd + `]Baris dua[-][""]`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getTextMessageString(&tc.msg, tc.paneWidth)
			if got != tc.want {
				t.Errorf("getTextMessageString() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestGetTextMessageString_WrappingRespectsBubbleWidth(t *testing.T) {
	ts := uint64(time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local).Unix())
	paneWidth := 80
	usable, maxMsg := messageLayoutWidths(paneWidth)

	longText := "Selamat pagi tim Perubahan Data Tempat Penimbunan pada PIB Jalur Hijau, mohon bantuannya untuk dapat diproses dokumen perubahan data."

	for _, fromMe := range []bool{false, true} {
		msg := messages.Message{
			Id:           "long1",
			FromMe:       fromMe,
			ContactShort: "Farhan",
			Timestamp:    ts,
			Text:         longText,
		}
		got := getTextMessageString(&msg, paneWidth)
		// Strip region tags via TextView to verify visual widths on screen.
		tv := tview.NewTextView().SetDynamicColors(true).SetRegions(true)
		tv.SetText(got)
		plain := tv.GetText(true)
		lines := strings.Split(plain, "\n")
		if len(lines) < 3 {
			t.Fatalf("fromMe=%v: expected wrapped body (>2 lines total), got %d lines:\n%s", fromMe, len(lines), plain)
		}
		for i, line := range lines {
			w := tview.TaggedStringWidth(tview.Escape(line))
			if w > usable {
				t.Errorf("fromMe=%v line %d width %d exceeds usable %d: %q", fromMe, i, w, usable, line)
			}
			trimmed := strings.TrimLeft(line, " ")
			if i > 0 {
				tw := tview.TaggedStringWidth(tview.Escape(trimmed))
				if tw > maxMsg {
					t.Errorf("fromMe=%v body line %d content width %d exceeds maxMsg %d: %q", fromMe, i, tw, maxMsg, trimmed)
				}
				if fromMe && !strings.HasPrefix(line, " ") {
					t.Errorf("fromMe=true body line %d should be right-padded, got %q", i, line)
				}
				if !fromMe && strings.HasPrefix(line, " ") {
					t.Errorf("fromMe=false body line %d should stay left-aligned, got %q", i, line)
				}
			}
		}
	}
}

func TestGetMessagesString(t *testing.T) {
	ts := uint64(time.Date(2026, 12, 26, 18, 49, 5, 0, time.Local).Unix())
	msgs := []messages.Message{
		{Id: "m1", ContactId: "dinda@s.whatsapp.net", ContactShort: "Dinda", Timestamp: ts, Text: "kanur?"},
		{Id: "m2", ContactId: "dinda@s.whatsapp.net", ContactShort: "Dinda", Timestamp: ts + 10, Text: "   \n\t  "},
		{Id: "m3", ContactId: "dinda@s.whatsapp.net", ContactShort: "Dinda", Timestamp: ts + 20, Text: "ohh wkwkw"},
		{Id: "m4", ContactId: "dinda@s.whatsapp.net", ContactShort: "Dinda", Timestamp: ts + 40, Text: "izin"},
		{Id: "m5", FromMe: true, Timestamp: ts + 45, Text: "iya"},
		{Id: "m6", FromMe: true, Timestamp: ts + 50, Text: "bentar ya"},
		{Id: "m7", FromMe: true, Timestamp: ts + 65, Text: "menit beda"},
	}

	got := getMessagesString(msgs, 50)
	want := formatMessage(&msgs[0], 50, true) + "\n" +
		formatMessage(&msgs[2], 50, false) + "\n" +
		formatMessage(&msgs[3], 50, false) + "\n" +
		"\n" +
		formatMessage(&msgs[4], 50, true) + "\n" +
		formatMessage(&msgs[5], 50, false) + "\n" +
		"\n" +
		formatMessage(&msgs[6], 50, true) + "\n"
	if got != want {
		t.Errorf("getMessagesString() =\n%q\nwant:\n%q", got, want)
	}

	// Verify rendered plain text matches the grouped visual layout.
	tv := tview.NewTextView().SetDynamicColors(true).SetRegions(true)
	tv.SetText(got)
	plain := tv.GetText(true)
	wantPrefix := "26/12 18:49 Dinda:\nkanur?\nohh wkwkw\nizin\n\n"
	if !strings.HasPrefix(plain, wantPrefix) {
		t.Errorf("rendered plain text =\n%q\nwant prefix:\n%q", plain, wantPrefix)
	}
}

func TestSameMessageGroup(t *testing.T) {
	base := uint64(time.Date(2026, 12, 26, 18, 49, 10, 0, time.Local).Unix())
	sameMin := uint64(time.Date(2026, 12, 26, 18, 49, 55, 0, time.Local).Unix())
	nextMin := uint64(time.Date(2026, 12, 26, 18, 50, 1, 0, time.Local).Unix())
	nextYear := uint64(time.Date(2027, 12, 26, 18, 49, 10, 0, time.Local).Unix())

	tests := []struct {
		name string
		a, b messages.Message
		want bool
	}{
		{
			name: "same contact same minute",
			a:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: base},
			b:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: sameMin},
			want: true,
		},
		{
			name: "same contact different minute",
			a:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: base},
			b:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: nextMin},
			want: false,
		},
		{
			name: "same contact same HH:MM different year",
			a:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: base},
			b:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: nextYear},
			want: false,
		},
		{
			name: "different contact IDs with same display name",
			a:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: base},
			b:    messages.Message{ContactId: "b@s", ContactShort: "Dinda", Timestamp: sameMin},
			want: false,
		},
		{
			name: "both FromMe same minute",
			a:    messages.Message{FromMe: true, Timestamp: base},
			b:    messages.Message{FromMe: true, Timestamp: sameMin},
			want: true,
		},
		{
			name: "contact then FromMe same minute",
			a:    messages.Message{ContactId: "a@s", ContactShort: "Dinda", Timestamp: base},
			b:    messages.Message{FromMe: true, Timestamp: sameMin},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameMessageGroup(&tc.a, &tc.b); got != tc.want {
				t.Errorf("sameMessageGroup() = %v, want %v", got, tc.want)
			}
		})
	}
}
