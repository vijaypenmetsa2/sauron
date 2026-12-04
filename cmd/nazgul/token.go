package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// The agent token is kept in a file only root/Administrators can read, not on
// the service's command line (which every local user can see with `ps` or in
// the service definition).

func tokenPath() string {
	if runtime.GOOS == "windows" {
		base := os.Getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "Nazgul", "token")
	}
	return "/etc/nazgul/token"
}

func loadToken() string {
	b, err := os.ReadFile(tokenPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func saveToken(tok string) error {
	p := tokenPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// Only SYSTEM (S-1-5-18) and Administrators (S-1-5-32-544); SIDs avoid
		// localized group names. Applied to the folder and the file.
		for _, target := range []string{filepath.Dir(p), p} {
			out, err := runCmd(15*time.Second, "icacls", target, "/inheritance:r", "/grant:r", "*S-1-5-18:F", "*S-1-5-32-544:F")
			if err != nil {
				return fmt.Errorf("restricting %s: %v %s", target, err, strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

// resolveToken picks the token: --token flag, then NAZGUL_TOKEN env, then the token file.
func resolveToken(flagTok string) (tok, source string) {
	if flagTok != "" {
		return flagTok, "flag"
	}
	if t := strings.TrimSpace(os.Getenv("NAZGUL_TOKEN")); t != "" {
		return t, "env"
	}
	if t := loadToken(); t != "" {
		return t, "file"
	}
	return "", ""
}
