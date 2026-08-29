package main

import (
	"github.com/gastownhall/gascity/internal/mail"
)

func (countOnlyMailProvider) Send(string, string, string, string) (mail.Message, error) {
	panic("unexpected Send")
}

func (countOnlyMailProvider) Inbox(string) ([]mail.Message, error) { panic("unexpected Inbox") }

func (countOnlyMailProvider) Get(string) (mail.Message, error) { panic("unexpected Get") }

func (countOnlyMailProvider) Read(string) (mail.Message, error) { panic("unexpected Read") }

func (countOnlyMailProvider) MarkRead(string) error { panic("unexpected MarkRead") }

func (countOnlyMailProvider) MarkUnread(string) error { panic("unexpected MarkUnread") }

func (countOnlyMailProvider) Archive(string) error { panic("unexpected Archive") }

func (countOnlyMailProvider) Delete(string) error { panic("unexpected Delete") }

func (countOnlyMailProvider) Check(string) ([]mail.Message, error) { panic("unexpected Check") }

func (countOnlyMailProvider) Reply(string, string, string, string) (mail.Message, error) {
	panic("unexpected Reply")
}

func (countOnlyMailProvider) Thread(string) ([]mail.Message, error) { panic("unexpected Thread") }

func (countOnlyMailProvider) All(string) ([]mail.Message, error) { panic("unexpected All") }

func (countOnlyMailProvider) Count(recipient string) (int, int, error) {
	switch recipient {
	case "sky":
		return 2, 1, nil
	case "gc-1":
		return 1, 1, nil
	default:
		return 0, 0, nil
	}
}
