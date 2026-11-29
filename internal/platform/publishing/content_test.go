package publishing

import (
	"errors"
	"testing"
)

func TestRenderTelegramEntities(t *testing.T) {
	msg, err := Render("**标题🌸** [文档](https://example.test/guide)")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text != "标题🌸 文档" || len(msg.Entities) != 2 ||
		msg.Entities[0].Type != "bold" || msg.Entities[0].Offset != 0 || msg.Entities[0].Length != 4 ||
		msg.Entities[1].Type != "text_link" || msg.Entities[1].Offset != 5 || msg.Entities[1].Length != 2 ||
		msg.Entities[1].URL != "https://example.test/guide" {
		t.Fatalf("unexpected publication: %+v", msg)
	}
	if _, err := Render(" \n "); !errors.Is(err, ErrInput) {
		t.Fatalf("empty publication: %v", err)
	}
}
