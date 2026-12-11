package main

import (
	"testing"
)

func TestWebExclusiveErr(t *testing.T) {
	web := webOptions{serveWeb: true}
	tests := []struct {
		name                               string
		manage, remote, upload, shell, git bool
		run, projectID, scope              string
		wantErr                            bool
	}{
		{name: "web alone ok", wantErr: false},
		{name: "manage conflicts", manage: true, wantErr: true},
		{name: "remote conflicts", remote: true, wantErr: true},
		{name: "upload conflicts", upload: true, wantErr: true},
		{name: "shell conflicts", shell: true, wantErr: true},
		{name: "git conflicts", git: true, wantErr: true},
		{name: "run conflicts", run: "t1", wantErr: true},
		{name: "project conflicts", projectID: "p1", wantErr: true},
		{name: "scope conflicts", scope: "sub", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := webExclusiveErr(web, tt.manage, tt.remote, tt.upload, tt.shell, tt.git, tt.run, tt.projectID, tt.scope)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
	// Non-web mode never errors, even with job flags set.
	if err := webExclusiveErr(webOptions{}, true, true, true, true, true, "t1", "p1", "sub"); err != nil {
		t.Fatalf("non-web must not error: %v", err)
	}
}
