//go:build acceptance_c

package tutorialgoldens

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	helpers "github.com/gastownhall/gascity/test/acceptance/helpers"
)

type tutorialSnapshot struct {
	pages map[string]*tutorialPage
}

type tutorialPage struct {
	RelativePath string
	Title        string
	Commands     []tutorialCommand
	Snippets     []tutorialSnippet
}

type tutorialCommand struct {
	Section string
	Line    int
	Text    string
}

type tutorialSnippet struct {
	Section  string
	Language string
	Line     int
	Body     string
}

type pageParser struct {
	lineNo           int
	currentSection   string
	inFence          bool
	fenceLang        string
	inMDXComment     bool
	currentSnippet   []string
	currentSnippetLn int
}

func loadTutorialSnapshot(t *testing.T) *tutorialSnapshot {
	t.Helper()
	snapshot, err := parseTutorialSnapshot()
	if err != nil {
		t.Fatalf("loading tutorial snapshot: %v", err)
	}
	return snapshot
}

func parseTutorialSnapshot() (*tutorialSnapshot, error) {
	files := []string{
		"01-cities-and-rigs.md",
		"02-agents.md",
		"03-sessions.md",
		"04-communication.md",
		"05-formulas.md",
		"06-beads.md",
		"07-orders.md",
	}
	root := filepath.Join(helpers.FindModuleRoot(), canonicalTutorialRoot)
	s := &tutorialSnapshot{pages: make(map[string]*tutorialPage, len(files))}
	for _, name := range files {
		rel := filepath.Join("docs", "tutorials", name)
		page, err := parseTutorialPage(filepath.Join(root, name), rel)
		if err != nil {
			return nil, err
		}
		s.pages[rel] = page
	}
	return s, nil
}

func parseTutorialPage(path, rel string) (*tutorialPage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	page := &tutorialPage{RelativePath: rel}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	parser := &pageParser{}
	for scanner.Scan() {
		parser.consume(page, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scanning %s: %w", rel, err)
	}
	return page, nil
}

func (p *pageParser) consume(page *tutorialPage, line string) {
	p.lineNo++
	trimmed := strings.TrimSpace(line)
	if p.consumeComment(trimmed) {
		return
	}
	p.consumeMetadata(page, trimmed)
	if p.consumeFence(page, trimmed) || !p.inFence {
		return
	}
	p.currentSnippet = append(p.currentSnippet, line)
	p.consumeCommand(page, line)
}

func (p *pageParser) consumeComment(line string) bool {
	if strings.Contains(line, "{/*") {
		p.inMDXComment = true
	}
	if !p.inMDXComment {
		return false
	}
	if strings.Contains(line, "*/}") {
		p.inMDXComment = false
	}
	return true
}

func (p *pageParser) consumeMetadata(page *tutorialPage, line string) {
	if strings.HasPrefix(line, "title: ") && page.Title == "" {
		page.Title = strings.Trim(strings.TrimPrefix(line, "title: "), `"`)
	}
	if strings.HasPrefix(line, "## ") {
		p.currentSection = strings.TrimSpace(strings.TrimPrefix(line, "## "))
	}
}

func (p *pageParser) consumeFence(page *tutorialPage, line string) bool {
	if !strings.HasPrefix(line, "```") {
		return false
	}
	if p.inFence {
		p.closeFence(page)
		return true
	}
	p.inFence = true
	p.fenceLang = strings.TrimSpace(strings.TrimPrefix(line, "```"))
	p.currentSnippetLn = p.lineNo + 1
	p.currentSnippet = nil
	return true
}

func (p *pageParser) closeFence(page *tutorialPage) {
	page.Snippets = append(page.Snippets, tutorialSnippet{
		Section:  p.currentSection,
		Language: p.fenceLang,
		Line:     p.currentSnippetLn,
		Body:     strings.Join(p.currentSnippet, "\n"),
	})
	p.inFence = false
	p.fenceLang = ""
	p.currentSnippet = nil
	p.currentSnippetLn = 0
}

func (p *pageParser) consumeCommand(page *tutorialPage, line string) {
	trimmed := strings.TrimSpace(line)
	if p.fenceLang != "shell" || !strings.HasPrefix(trimmed, "$ ") {
		return
	}
	page.Commands = append(page.Commands, tutorialCommand{
		Section: p.currentSection,
		Line:    p.lineNo,
		Text:    strings.TrimSpace(strings.TrimPrefix(trimmed, "$ ")),
	})
}
