// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"bytes"
	"context"
	"errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/output"
)

// timeoutErr is the error of a connect nobody answered (net.Error with
// Timeout).
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// withDial replaces the check of port 22 for the test: no test connects to
// a network outside its process (#1707).
func withDial(t *testing.T, dial func(context.Context, string, time.Duration) error) {
	t.Helper()
	prev := DialSSH
	DialSSH = dial
	t.Cleanup(func() { DialSSH = prev })
}

// CLAUDE.md §6, axis 2 (#457): the wait for SSH says the state of port 22
// as seen from the machine evo runs on — refused, no answer — once per change, not
// only that time passes; and the check is the one DialSSH, so the branches
// are decided by the test, not by the network it runs in (#1707).
func TestWaitForSSHPort_SaysThePortState(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want portState
	}{
		{"refused", errors.New("connect: connection refused"), portRefused},
		{"no answer", timeoutErr{}, portSilent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			withDial(t, func(_ context.Context, addr string, _ time.Duration) error {
				calls++
				if addr != "203.0.113.7:22" {
					t.Errorf("dialled %s", addr)
				}
				return tc.err
			})
			var buf bytes.Buffer
			show := &Progress{P: output.NewWithWriter(&buf, output.ModePlain, false)}
			open, seen := waitForSSHPort(context.Background(), "203.0.113.7", 30*time.Millisecond, show)
			if open || seen != tc.want || calls == 0 {
				t.Fatalf("open %v, state %v after %d checks; want closed, %v", open, seen, calls, tc.want)
			}
			if n := strings.Count(buf.String(), "203.0.113.7"); n != 1 {
				t.Errorf("the state of port 22 said %d times, want once:\n%s", n, buf.String())
			}
		})
	}
	withDial(t, func(context.Context, string, time.Duration) error { return nil })
	if open, _ := waitForSSHPort(context.Background(), "203.0.113.7", time.Second, &Progress{}); !open {
		t.Fatal("an accepted connect is an open port")
	}
}

// The note names what the check saw and where from: no answer does not
// claim the VM boots — a rule that drops the packets gives the same — and
// names the security group as the next check; a refusal names sshd (#1707).
func TestSSHUnreachedNote_SaysTheFactNotACause(t *testing.T) {
	// The words of the fact as an agent over MCP reads them (English); the
	// Russian CLI says the same in its language (#1835).
	was := i18n.Lang()
	i18n.SetLang(i18n.EN)
	t.Cleanup(func() { i18n.SetLang(was) })
	silent := sshUnreachedNote("203.0.113.7", 2*time.Minute, portSilent)
	for _, want := range []string{"did not answer", "from the machine evo runs on", "within 2m0s", "security group", "does not tell which"} {
		if !strings.Contains(silent, want) {
			t.Errorf("no answer: %q lacks %q", silent, want)
		}
	}
	if strings.Contains(silent, "blame") {
		t.Errorf("no answer still rules out security groups: %s", silent)
	}
	if refused := sshUnreachedNote("203.0.113.7", time.Minute, portRefused); !strings.Contains(refused, "refused") || !strings.Contains(refused, "may still be starting") || strings.Contains(refused, "is still starting") {
		t.Errorf("refused: %s", refused)
	}
	if none := sshUnreachedNote("203.0.113.7", 0, portUnchecked); !strings.Contains(none, "not checked") {
		t.Errorf("unchecked: %s", none)
	}
}

// QA-R4-03 regression: when SSH port 22 is open, finishApply must localize the
// note in Russian without leaking English phrases and without trailing "."
// that produces ".;" when joined with follow-up notes.
func TestFinishApply_SSHOpenNoteLocalizedWithoutDoublePunctuation(t *testing.T) {
	origLang := i18n.Lang()
	prevWait := SSHPortWait
	SSHPortWait = time.Second
	t.Cleanup(func() {
		i18n.SetLang(origLang)
		SSHPortWait = prevWait
	})
	withDial(t, func(context.Context, string, time.Duration) error { return nil })

	for _, tc := range []struct {
		lang      string
		wantSub   string
		denySub   string
		opWantSub string
	}{
		{
			lang:      i18n.RU,
			wantSub:   "порт SSH 22 открыт — можно подключаться командой ssh выше",
			denySub:   "SSH port 22 is open",
			opWantSub: "порт SSH 22 открыт",
		},
		{
			lang:      i18n.EN,
			wantSub:   "SSH port 22 is open — connect now with the ssh command above",
			denySub:   "порт SSH 22 открыт",
			opWantSub: "SSH port 22 is open",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			open, _ := waitForSSHPort(context.Background(), "203.0.113.7", time.Second, nil)
			if !open {
				t.Fatal("expected open SSH port")
			}
			note := joinNotes(
				i18n.T("public IP attached", "публичный IP подключён"),
				i18n.T("SSH port 22 is open — connect now with the ssh command above", "порт SSH 22 открыт — можно подключаться командой ssh выше"),
				i18n.T("Connect with the ssh command above (agent deploy key).", "Подключайтесь командой ssh выше (ключ развёртывания агента)."),
			)
			if !strings.Contains(note, tc.wantSub) {
				t.Errorf("%s note missing %q: %q", tc.lang, tc.wantSub, note)
			}
			if strings.Contains(note, tc.denySub) {
				t.Errorf("%s note leaked other language %q: %q", tc.lang, tc.denySub, note)
			}
			if strings.Contains(note, ".;") {
				t.Errorf("%s note has double punctuation '.;': %q", tc.lang, note)
			}
			opNote := i18n.T("SSH port 22 is open", "порт SSH 22 открыт")
			if opNote != tc.opWantSub || strings.HasSuffix(opNote, ".") {
				t.Errorf("%s operator note = %q, want %q without trailing period", tc.lang, opNote, tc.opWantSub)
			}
		})
	}
}
