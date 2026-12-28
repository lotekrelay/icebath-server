package install

import (
	"bytes"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// Sample commit hash and timestamp for build marker tests.
const builtCommit = "81488371a43149e1418ccf390a25df6283f9a5ee"

var builtTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// builtText prepends the runtime marker prefix to an ldflags payload.
func builtText(values string) string {
	return string(builtStart()) + values
}

// Module paths for a program that another module builds around the server and for a program that only runs a server in its own process.
const (
	aroundModule   = "example.com/around/v3"
	embedderModule = "example.com/notes"
)

// recordOf returns the build record for the main package at folder in the module main, built with the server module at version when
// main is another module. A version that starts with a slash is a folder that replaces the server module.
func recordOf(main, folder, version string) *debug.BuildInfo {
	info := &debug.BuildInfo{Path: main + folder, Main: debug.Module{Path: main, Version: "v3.1.0"}}
	info.Settings = []debug.BuildSetting{{Key: "vcs.revision", Value: builtCommit}, {Key: "vcs.modified", Value: "true"}}
	if main == serverModule {
		return info
	}
	dep := &debug.Module{Path: serverModule, Version: version}
	if strings.HasPrefix(version, "/") {
		dep.Version, dep.Replace = "v2.4.0", &debug.Module{Path: version}
	}
	info.Deps = []*debug.Module{{Path: "example.com/other", Version: "v1.0.0"}, dep}
	return info
}

func TestIsProgramTellsAnIcebathProgramByItsFolderAndTheServerItHolds(t *testing.T) {
	apart := recordOf(aroundModule, programFolder, "v2.4.0")
	apart.Deps = apart.Deps[:1]
	for _, c := range []struct {
		name string
		info *debug.BuildInfo
		want bool
	}{
		{"the standalone server this module builds", recordOf(serverModule, programFolder, ""), true},
		{"the program another module builds around the server", recordOf(aroundModule, programFolder, "v2.4.0"), true},
		{"that program built with a folder for the server module", recordOf(aroundModule, programFolder, "/src/server"), true},
		{"another main package in this module", recordOf(serverModule, "/internal/update/internal/archive", ""), false},
		{"a program that only runs a server in its own process", recordOf(embedderModule, "/cmd/notes", "v2.4.0"), false},
		{"a main package at the root of another module", recordOf(embedderModule, "", "v2.4.0"), false},
		{"a cmd/icebath folder in a module without the server", apart, false},
		{"a cmd/icebath folder below the module root", recordOf(aroundModule, "/tools"+programFolder, "v2.4.0"), false},
		{"a build from files with no module", &debug.BuildInfo{Path: "command-line-arguments"}, false},
	} {
		if got := isProgram(c.info); got != c.want {
			t.Errorf("%s: isProgram is %t, want %t", c.name, got, c.want)
		}
	}
}

func TestBuiltWithReadsTheVersionOfTheServerModuleABinaryWasBuiltWith(t *testing.T) {
	for _, c := range []struct {
		name, version, want string
	}{
		{"a release", "v2.4.0", "v2.4.0"},
		{"a release with changes", "v2.4.0+dirty", "v2.4.0"},
		{"a pseudo-version", "v2.4.1-0.20261201120000-81488371a431", "v2.4.1-0.20261201120000-81488371a431"},
		{"a development build", "(devel)", ""},
		{"a folder that replaces the module", "/src/server", ""},
	} {
		got, holds := builtWith(recordOf(aroundModule, programFolder, c.version))
		if !holds || got != c.want {
			t.Errorf("%s: built with %q (holds %t), want %q", c.name, got, holds, c.want)
		}
	}
	if got, holds := builtWith(recordOf(serverModule, programFolder, "")); holds || got != "" {
		t.Errorf("the server module's own binary: built with %q (holds %t), want it without the dependency", got, holds)
	}
}

func TestWithinKeepsTheServerVersionAndNoneOfTheProgramsOwnCommit(t *testing.T) {
	info := recordOf(embedderModule, "/cmd/notes", "v2.4.0")
	own := fromInfo(info)
	if own.Version != "v3.1.0" || own.Commit != builtCommit || !own.Modified {
		t.Fatalf("the program's own build is %+v, want version v3.1.0 at %s with changes", own, builtCommit)
	}
	own.Time = builtTime
	got := within(info, own)
	if got.Version != "v2.4.0" || got.Commit != "" || !got.Time.IsZero() || got.Modified {
		t.Errorf("within gave %+v, want version v2.4.0 with no commit, time or changes", got)
	}
	if got.Go != own.Go || got.OS != own.OS || got.Tags != own.Tags {
		t.Errorf("within changed the toolchain or platform: got %+v, want them as in %+v", got, own)
	}
}

func TestGivenOfReadsTheValuesARecipeGives(t *testing.T) {
	for _, c := range []struct {
		name, values string
		want         given
	}{
		{"all three", "v1.4.2," + builtCommit + ",2026-12-01T12:00:00Z,", given{"v1.4.2", builtCommit, builtTime}},
		{"prerelease", "v1.5.0-main.4," + builtCommit + ",,", given{version: "v1.5.0-main.4", commit: builtCommit}},
		{"version without v prefix", "1.4.2,,,", given{version: "v1.4.2"}},
		{"commit only (Nix style)", "," + builtCommit + ",,", given{commit: builtCommit}},
		{"SHA-256 commit", "," + strings.Repeat("ab", 32) + ",,", given{commit: strings.Repeat("ab", 32)}},
		{"short commit prefix", ",8148837,,", given{commit: "8148837"}},
		{"timestamp with timezone offset", ",,2026-12-01T04:00:00-08:00,", given{at: builtTime}},
		{"empty fields", ",,,", given{}},
		{"ignores trailing text after third comma", "v1.4.2,,,v9.9.9,", given{version: "v1.4.2"}},
	} {
		got, ok := givenOf([]byte(c.values))
		if !ok {
			t.Errorf("%s: failed to parse %q", c.name, c.values)
			continue
		}
		if got.version != c.want.version || got.commit != c.want.commit || !got.at.Equal(c.want.at) {
			t.Errorf("%s: parsed %q as %+v, want %+v", c.name, c.values, got, c.want)
		}
	}
}

func TestGivenOfRefusesWhatNoRecipeGives(t *testing.T) {
	for name, values := range map[string]string{
		"empty input":                "",
		"too few commas":             "v1.4.2," + builtCommit + ",",
		"invalid version":            "v1.4,,,",
		"version with leading space": " v1.4.2,,,",
		"commit shorter than 7 hex":  "v1.4.2,814883,,",
		"uppercase commit hash":      "v1.4.2," + strings.ToUpper(builtCommit) + ",,",
		"commit longer than 64 hex":  "v1.4.2," + strings.Repeat("ab", 33) + ",,",
		"invalid timestamp":          "v1.4.2,,yesterday,",
		"field exceeds max length":   strings.Repeat("1", builtValue+1) + ",,,",
		"false-positive prefix text": " is the word the value starts with",
	} {
		if got, ok := givenOf([]byte(values)); ok {
			t.Errorf("%s: unexpectedly parsed %q as %+v", name, values, got)
		}
	}
}

func TestScanMarksFindsWhatABuildWasGivenAndTheEpoch(t *testing.T) {
	text := "\x7fELF" + strings.Repeat("\x00", 4096) + builtText("v2.0.1,"+builtCommit+",2026-12-01T12:00:00Z,") + "trailing binary data" +
		strings.Repeat("\x90", 4096) + epochMark + "more binary data"
	found, err := scanMarks(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if found.built == nil || found.built.version != "v2.0.1" || found.built.commit != builtCommit || !found.built.at.Equal(builtTime) {
		t.Errorf("parsed built metadata as %+v, want v2.0.1/%s", found.built, builtCommit)
	}
	if want := markOf([]byte(epochMark)).epoch; found.epoch != want || want <= 0 {
		t.Errorf("parsed epoch %d, want %d (> 0)", found.epoch, want)
	}
}

func TestScanMarksFindsNoneInBytesThatHoldNone(t *testing.T) {
	found, err := scanMarks(strings.NewReader(strings.Repeat("binary data without markers ", 100_000)))
	if err != nil {
		t.Fatal(err)
	}
	if found.built != nil || found.epoch != 0 {
		t.Errorf("unexpectedly found built=%+v epoch=%d in unmarked bytes", found.built, found.epoch)
	}
}

func TestScanMarksPassesAStartThatBeginsNoValue(t *testing.T) {
	text := builtText("false positive prefix, ") + strings.Repeat("x", 300) + builtText(","+builtCommit+",,")
	found, err := scanMarks(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if found.built == nil || found.built.commit != builtCommit || found.built.version != "" {
		t.Errorf("parsed built metadata as %+v, want commit=%s", found.built, builtCommit)
	}
}

// Verify markers split across 1 MiB chunk boundaries are detected at every byte offset.
func TestScanMarksFindsAMarkCutByTheEndOfAPiece(t *testing.T) {
	const piece = 1 << 20
	value := builtText("v2.0.1," + builtCommit + ",2026-12-01T12:00:00Z,")
	for _, mark := range []string{value, epochMark} {
		for _, end := range []int{piece, 2 * piece} {
			for cut := 0; cut <= len(mark); cut++ {
				var data bytes.Buffer
				data.WriteString(strings.Repeat("\x01", end-cut))
				data.WriteString(mark)
				data.WriteString(strings.Repeat("\x02", piece/2))
				found, err := scanMarks(&data)
				if err != nil {
					t.Fatal(err)
				}
				if mark == value && (found.built == nil || found.built.version != "v2.0.1" || found.built.commit != builtCommit) {
					t.Fatalf("marker split with %d bytes before chunk boundary at %d parsed as %+v", cut, end, found.built)
				}
				if mark == epochMark && found.epoch <= 0 {
					t.Fatalf("epoch marker split with %d bytes before chunk boundary at %d was not found", cut, end)
				}
			}
		}
	}
}
