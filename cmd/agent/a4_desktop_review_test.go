package main

import (
	"errors"
	"testing"
)

type failingAdvInput struct{ recInput }

func (f *failingAdvInput) SendCAD() error        { return errors.New("sas denied") }
func (f *failingAdvInput) TypeText(string) error { return errors.New("no input desktop") }
func (f *failingAdvInput) DeskInputMeta() deskInputMeta {
	return deskInputMeta{Desktop: "Winlogon", InputDesktopOK: true}
}

// r1-12 / r1-6: actions get the real injection result through the pump, and
// the desktop-state query runs on the pump goroutine.
func TestDeskInputPumpActionsReportErrors(t *testing.T) {
	inp := newDeskInputPump(&failingAdvInput{})
	defer inp.Close()
	adv, ok := inp.(deskAdvancedInput)
	if !ok {
		t.Fatal("advanced input lost by the pump")
	}
	if err := adv.SendCAD(); err == nil {
		t.Fatal("SendCAD failure reported as success")
	}
	if err := deskDoTypeText(inp, "secret", false); err == nil {
		t.Fatal("type_text failure reported as success")
	}
	if m := adv.DeskInputMeta(); m.Desktop != "Winlogon" || !m.InputDesktopOK {
		t.Fatalf("meta = %+v", m)
	}
}
