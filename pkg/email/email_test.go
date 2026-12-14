package email

import "testing"

func TestValidate(t *testing.T) {
	ok := Message{To: "a@example.com", Subject: "Hi", Text: "body"}
	if err := Validate(ok); err != nil {
		t.Fatalf("valid message: %v", err)
	}
	bad := map[string]Message{
		"display name":    {To: "A <a@example.com>", Subject: "Hi", Text: "b"},
		"no recipient":    {Subject: "Hi", Text: "b"},
		"subject newline": {To: "a@example.com", Subject: "Hi\r\nBcc: x@example.com", Text: "b"},
		"empty subject":   {To: "a@example.com", Subject: " ", Text: "b"},
		"no body":         {To: "a@example.com", Subject: "Hi"},
		"bad reply-to":    {To: "a@example.com", ReplyTo: "operator", Subject: "Hi", Text: "b"},
		"two recipients":  {To: "a@example.com, b@example.com", Subject: "Hi", Text: "b"},
	}
	for name, m := range bad {
		if Validate(m) == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if !IsAddress("a@example.com") || IsAddress("operator") {
		t.Error("IsAddress")
	}
}
