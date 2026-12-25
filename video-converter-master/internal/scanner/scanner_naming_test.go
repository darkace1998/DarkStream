package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/darkace1998/video-converter-common/models"
)

// outputsBySource scans root and returns the relative output path per source.
func outputsBySource(t *testing.T, s *Scanner) map[string]string {
	t.Helper()
	jobs, err := s.ScanDirectory()
	if err != nil {
		t.Fatal(err)
	}
	return relativeOutputs(t, s, jobs)
}

func relativeOutputs(t *testing.T, s *Scanner, jobs []*models.Job) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, job := range jobs {
		rel, err := filepath.Rel(s.OutputBase, job.OutputPath)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(job.SourcePath)] = rel
	}
	return out
}

func writeFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScanOutputNames(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, "Movie.MKV", "a.avi", "a.mkv")
	s := New(root, []string{extMKV, extAVI}, t.TempDir())

	want := map[string]string{
		"Movie.MKV": "Movie.mp4",
		"a.avi":     "a.avi.mp4",
		"a.mkv":     "a.mkv.mp4",
	}
	got := outputsBySource(t, s)
	for source, output := range want {
		if got[source] != output {
			t.Errorf("scan: output of %s = %q, want %q", source, got[source], output)
		}
		// The watcher uses ProcessFile and must agree with the scan.
		job, err := s.ProcessFile(filepath.Join(root, source))
		if err != nil || job == nil {
			t.Fatalf("ProcessFile(%s) = %v, %v", source, job, err)
		}
		if rel := relativeOutputs(t, s, []*models.Job{job})[source]; rel != output {
			t.Errorf("ProcessFile: output of %s = %q, want %q", source, rel, output)
		}
	}
}

// One sibling's output must not make the other one look converted.
func TestScanSharedStemNeedsOwnOutput(t *testing.T) {
	root, output := t.TempDir(), t.TempDir()
	writeFiles(t, root, "a.avi", "a.mkv")
	writeFiles(t, output, "a.mp4", "a.mkv.webm")
	got := outputsBySource(t, New(root, []string{extMKV, extAVI}, output))
	if len(got) != 1 || got["a.avi"] == "" {
		t.Errorf("only a.avi still needs converting, got %v", got)
	}
}

// Earlier versions wrote "Movie.MKV.mp4" for upper-case extensions.
func TestScanRecognisesLegacyUpperCaseOutput(t *testing.T) {
	root, output := t.TempDir(), t.TempDir()
	writeFiles(t, root, "Movie.MKV")
	writeFiles(t, output, "Movie.MKV.mp4")
	if got := outputsBySource(t, New(root, []string{extMKV}, output)); len(got) != 0 {
		t.Errorf("already converted source queued again: %v", got)
	}
}

func TestFileIsNotItsOwnDuplicate(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, "a.mkv")
	s := New(root, []string{extMKV}, t.TempDir())
	opts := s.GetOptions()
	opts.DetectDuplicates = true
	s.SetOptions(opts)
	for i := range 2 {
		job, err := s.ProcessFile(filepath.Join(root, "a.mkv"))
		if err != nil || job == nil {
			t.Fatalf("pass %d: job = %v, err = %v", i, job, err)
		}
	}
}
