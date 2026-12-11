package manage

import (
	"testing"

	"preflight/internal/config"

	tea "github.com/charmbracelet/bubbletea"
)

func TestValidSteps(t *testing.T) {
	tests := []struct {
		name    string
		rows    [][5]string
		want    []config.TaskStep
		wantErr string
	}{
		{name: "empty editor", rows: nil, want: nil, wantErr: ""},
		{name: "blank rows skipped", rows: [][5]string{{"", "", "", "", ""}}, want: nil, wantErr: ""},
		{name: "full rows", rows: [][5]string{{"a", "dir", "make", "", "run"}, {"b", "", "up", "", ""}},
			want:    []config.TaskStep{{AccountID: "a", Workdir: "dir", Run: "make"}, {AccountID: "b", Run: "up"}},
			wantErr: ""},
		{name: "login shell kept", rows: [][5]string{{"a", "dir", "make", "bash -lc", "run"}},
			want:    []config.TaskStep{{AccountID: "a", Workdir: "dir", Run: "make", Shell: "bash -lc"}},
			wantErr: ""},
		{name: "missing account", rows: [][5]string{{"", "dir", "make", "", "run"}}, wantErr: "row 1: account is required"},
		{name: "missing command", rows: [][5]string{{"a", "", "  ", "", "run"}}, wantErr: "row 1: command is required"},
		{name: "upload row", rows: [][5]string{{"a", "dist/app.bin", "/opt/app/app.bin", "", "upload"}},
			want:    []config.TaskStep{{AccountID: "a", Upload: "dist/app.bin", Remote: "/opt/app/app.bin"}},
			wantErr: ""},
		{name: "mixed run and upload", rows: [][5]string{{"a", "", "stop", "", ""}, {"a", "dist/app.bin", "/srv/app.bin", "", "upload"}},
			want: []config.TaskStep{
				{AccountID: "a", Run: "stop"},
				{AccountID: "a", Upload: "dist/app.bin", Remote: "/srv/app.bin"},
			},
			wantErr: ""},
		{name: "upload missing local", rows: [][5]string{{"a", "", "/srv/app.bin", "", "upload"}}, wantErr: "row 1: local path is required"},
		{name: "upload missing remote", rows: [][5]string{{"a", "dist/app.bin", "", "", "upload"}}, wantErr: "row 1: remote path is required"},
		{name: "upload rejects shell", rows: [][5]string{{"a", "dist/app.bin", "/srv/app.bin", "bash -lc", "upload"}}, wantErr: "row 1: shell applies to run steps only"},
		{name: "bad kind", rows: [][5]string{{"a", "", "x", "", "sync"}}, wantErr: "row 1: kind must be run or upload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &stepEditor{}
			for _, row := range tt.rows {
				e.rows = append(e.rows, newStepInputRow(row[0], row[1], row[2], row[3], row[4]))
			}
			got, err := e.validSteps()
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("validSteps() = %v, want %q", got, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("validSteps() = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("validSteps()[%d] = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestStepEditorApplyCancel(t *testing.T) {
	e := newStepEditor([]config.TaskStep{{AccountID: "a", Run: "x"}}, []string{"a"})
	if _, err := e.Update(tea.KeyMsg{Type: tea.KeyEnter}); err == nil || err.Error() != "task steps saved" {
		t.Fatalf("enter should apply: %v", err)
	}
	if len(e.result) != 1 || e.result[0].Run != "x" {
		t.Fatalf("result = %+v", e.result)
	}

	e = newStepEditor(nil, nil)
	if _, err := e.Update(tea.KeyMsg{Type: tea.KeyEsc}); err == nil || err.Error() != "task steps cancelled" {
		t.Fatalf("esc should cancel: %v", err)
	}
}

func TestStepEditorKindToggle(t *testing.T) {
	e := newStepEditor(nil, []string{"a"})
	e = sendStepKey(e, "ctrl+right") // jump to kind column
	if e.column != 4 {
		t.Fatalf("column = %d, want kind column", e.column)
	}
	e = sendStepKey(e, "tab") // empty kind -> upload, stays put
	if got := e.rows[0].inputs[4].Value(); got != config.TaskStepUpload {
		t.Fatalf("kind = %q, want upload after first tab", got)
	}
	if e.column != 4 {
		t.Fatalf("column = %d, want kind column after toggle", e.column)
	}
	e = sendStepKey(e, "tab") // upload -> run
	if got := e.rows[0].inputs[4].Value(); got != config.TaskStepRun {
		t.Fatalf("kind = %q, want run after second tab", got)
	}
}

func TestStepEditorAccountCompletion(t *testing.T) {
	e := newStepEditor(nil, []string{"kiosks", "kiosk-root"})
	e = sendStepKey(e, "kio")
	e = sendStepKey(e, "tab") // several matches -> popup
	if e.popup == nil || len(e.popup) != 2 {
		t.Fatalf("expected account popup, got %v", e.popup)
	}
	e = sendStepKey(e, "enter") // pick first
	if got := e.rows[0].inputs[0].Value(); got != "kiosks" {
		t.Fatalf("account = %q, want kiosks", got)
	}

	e = newStepEditor(nil, []string{"kiosks"})
	e = sendStepKey(e, "kiosks")
	e = sendStepKey(e, "tab") // exact match advances to workdir
	if e.column != 1 {
		t.Fatalf("column = %d, want workdir after exact match", e.column)
	}

	e = newStepEditor(nil, []string{"kiosks"})
	e = sendStepKey(e, "ghost")
	e = sendStepKey(e, "tab") // no match stays put
	if e.column != 0 || e.status == "" {
		t.Fatalf("no-match should stay with a status: col=%d status=%q", e.column, e.status)
	}
}

func TestStepEditorUploadRoundTrip(t *testing.T) {
	steps := []config.TaskStep{{AccountID: "a", Upload: "dist/app.bin", Remote: "/srv/app.bin"}}
	e := newStepEditor(steps, []string{"a"})
	if _, err := e.Update(tea.KeyMsg{Type: tea.KeyEnter}); err == nil || err.Error() != "task steps saved" {
		t.Fatalf("enter should apply: %v", err)
	}
	if len(e.result) != 1 || e.result[0].Upload != "dist/app.bin" || e.result[0].Remote != "/srv/app.bin" {
		t.Fatalf("result = %+v, want upload step preserved", e.result)
	}
}

func TestStepEditorRows(t *testing.T) {
	e := newStepEditor(nil, []string{"a"})
	if len(e.rows) != 1 {
		t.Fatalf("empty editor should start with one row, got %d", len(e.rows))
	}
	e = sendStepKey(e, "ctrl+n")
	if len(e.rows) != 2 || e.cursor != 1 {
		t.Fatalf("add should append a focused row: rows=%d cursor=%d", len(e.rows), e.cursor)
	}
	e = sendStepKey(e, "ctrl+up")
	if e.cursor != 0 {
		t.Fatalf("reorder should move the row up: cursor=%d", e.cursor)
	}
	e = sendStepKey(e, "ctrl+d")
	if len(e.rows) != 1 {
		t.Fatalf("delete should remove the row: rows=%d", len(e.rows))
	}
}

func sendStepKey(e *stepEditor, s string) *stepEditor {
	var msg tea.KeyMsg
	switch s {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	case "tab":
		msg = tea.KeyMsg{Type: tea.KeyTab}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
	updated, _ := e.Update(msg)
	_ = updated
	return e
}

func TestStepEditorPreservesBecome(t *testing.T) {
	// Editing a step's other columns must not drop its escalation block:
	// that would silently downgrade a privileged step to the login user.
	become := &config.BecomeConfig{User: "root"}
	steps := []config.TaskStep{
		{AccountID: "a", Run: "systemctl restart php-fpm", Become: become},
		{AccountID: "a", Run: "make build"},
	}
	e := newStepEditor(steps, []string{"a"})
	// Change the first row's command, leaving the rest untouched.
	e.rows[0].inputs[2].SetValue("systemctl reload php-fpm")

	got, err := e.validSteps()
	if err != nil {
		t.Fatalf("validSteps: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(got))
	}
	if got[0].Become == nil || got[0].Become.User != "root" {
		t.Fatalf("become was dropped from the edited step: %+v", got[0])
	}
	if got[0].Run != "systemctl reload php-fpm" {
		t.Fatalf("command edit lost: %q", got[0].Run)
	}
	if got[1].Become != nil {
		t.Fatalf("become leaked to an unrelated step: %+v", got[1])
	}
}

func TestStepEditorRejectsBecomeOnUploadRow(t *testing.T) {
	// Converting a privileged run step to an upload must fail loudly rather
	// than silently keeping (or dropping) the become block.
	e := newStepEditor([]config.TaskStep{{
		AccountID: "a", Run: "id", Become: &config.BecomeConfig{User: "root"},
	}}, []string{"a"})
	e.rows[0].inputs[1].SetValue("dist/app.bin")
	e.rows[0].inputs[2].SetValue("/srv/app.bin")
	e.rows[0].inputs[4].SetValue(config.TaskStepUpload)

	if _, err := e.validSteps(); err == nil {
		t.Fatal("expected an error converting a become step to an upload")
	}
}
