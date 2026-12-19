package engine

import (
	"regexp"
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

const policyTailLimit = 16 << 10

type policyAction struct {
	reply     []byte
	finishNow bool
}

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

var forbiddenPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?is)\bcommand\s+` + "`[^`\\r\\n]{1,500}`" + `\s+is\s+forbidden\b`),
	regexp.MustCompile(`(?is)\bcommand\s+[^\r\n]{1,500}\b(is|are)\s+forbidden\b`),
	regexp.MustCompile(`(?is)命令\s*` + "`?[^`\\r\\n]{1,500}`?" + `\s*是被禁止的`),
	regexp.MustCompile(`(?is)команда\s+[^\r\n]{1,500}\s+запрещена`),
	regexp.MustCompile(`(?is)명령\s*` + "`?[^`\\r\\n]{1,500}`?" + `\s*는\s*금지`),
	regexp.MustCompile(`(?is)コマンド\s*` + "`?[^`\\r\\n]{1,500}`?" + `\s*は禁止されています`),
	regexp.MustCompile(`(?is)\b(comando|el comando)\s+[^\r\n]{1,500}\s+(está|está)\s+(proibido|prohibido)`),
}

func appendPolicyTail(tail, chunk []byte) []byte {
	tail = append(tail, chunk...)
	if len(tail) > policyTailLimit {
		tail = append(tail[:0], tail[len(tail)-policyTailLimit:]...)
	}
	return tail
}

func cleanPolicyText(data []byte) string {
	text := ansiEscapePattern.ReplaceAllString(string(data), "")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\b", "")
	return text
}

func policySnippet(text, keyword string) string {
	lowerKeyword := strings.ToLower(keyword)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if keyword == "" || strings.Contains(strings.ToLower(line), lowerKeyword) {
			line = strings.Join(strings.Fields(line), " ")
			if len(line) > 320 {
				line = line[:320]
			}
			return line
		}
	}
	compact := strings.Join(strings.Fields(text), " ")
	if len(compact) > 320 {
		compact = compact[len(compact)-320:]
	}
	return compact
}

func policyLineSuffix(text string, keywords []string) (string, bool) {
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		for _, keyword := range keywords {
			if strings.HasSuffix(lower, strings.ToLower(keyword)) {
				if len(line) > 320 {
					line = line[len(line)-320:]
				}
				return line, true
			}
		}
	}
	return "", false
}

func matchForbiddenCommand(text string) (string, bool) {
	for _, pattern := range forbiddenPatterns {
		if match := pattern.FindString(text); match != "" {
			return policySnippet(text, match), true
		}
	}
	return "", false
}

// inspectPolicyOutput watches Koko command-filter prompts. KoKo intercepts
// matching input lines before the remote shell sees them; handling the prompt
// here avoids a session that hangs forever waiting for a shell completion.
func inspectPolicyOutput(active *runningOperation, rawReady bool, chunk []byte) *policyAction {
	if active.policyError != nil {
		return nil
	}
	active.policyTail = appendPolicyTail(active.policyTail, chunk)
	text := cleanPolicyText(active.policyTail)
	lower := strings.ToLower(text)
	finishNow := !active.raw || !rawReady

	switch active.policyState {
	case "":
		if strings.Contains(lower, "[y/n]") {
			reviewKeywords := []string{"requires review", "需要复核", "需要複核", "レビューアが確認します", "requiere revisión", "검토해야", "precisa de revisão", "требует проверки"}
			warningKeywords := []string{"risky", "存在风险", "存在風險", "警告通知", "リスク", "riesgoso", "위험합니다", "arriscado", "риск"}
			for _, keyword := range reviewKeywords {
				if strings.Contains(lower, strings.ToLower(keyword)) {
					snippet := policySnippet(text, keyword)
					if active.confirmReview {
						active.policyState = "review-pending"
						active.snapshot.Notice = "JumpServer command review submitted; waiting for reviewer approval. Use wait/read, or cancel to withdraw."
						return &policyAction{reply: []byte("y")}
					}
					active.policyState = "review-cancel"
					active.snapshot.Notice = "JumpServer requires command review; the command was cancelled and not executed."
					active.policyError = model.Errorf("COMMAND_REVIEW_REQUIRED", "JumpServer requires command review before running this command; re-run with confirm_review=true to submit it for approval, or run it in the JumpServer web terminal. Server prompt: %s", snippet)
					return &policyAction{reply: []byte("n"), finishNow: finishNow}
				}
			}
			for _, keyword := range warningKeywords {
				if strings.Contains(lower, strings.ToLower(keyword)) {
					snippet := policySnippet(text, keyword)
					active.policyState = "warning-cancel"
					active.snapshot.Notice = "JumpServer requested warning confirmation; the command was cancelled and not executed."
					active.policyError = model.Errorf("COMMAND_CONFIRMATION_REQUIRED", "JumpServer intercepted the command with a risk warning confirmation prompt; JumpOver does not auto-confirm it. Run it in the JumpServer web terminal or adjust the command. Server prompt: %s", snippet)
					return &policyAction{reply: []byte("n"), finishNow: finishNow}
				}
			}
		}
		if snippet, forbidden := matchForbiddenCommand(text); forbidden {
			active.policyState = "forbidden"
			active.snapshot.Notice = "JumpServer rejected the command by policy."
			active.policyError = model.Errorf("COMMAND_FORBIDDEN", "JumpServer rejected the command by policy: %s", snippet)
			return &policyAction{finishNow: finishNow}
		}
	case "review-pending":
		approvedKeywords := []string{"approved", "审核通过", "審核通過", "承認されました", "aprobado", "aprovado", "одобрено"}
		if _, ok := policyLineSuffix(text, approvedKeywords); ok {
			active.policyState = "review-approved"
			active.snapshot.Notice = ""
			return nil
		}
		rejectedKeywords := []string{"rejected", "审核拒绝", "審核拒絕", "拒否されました", "rechazado", "rejeitado", "отклонено"}
		if snippet, ok := policyLineSuffix(text, rejectedKeywords); ok {
			active.policyState = "review-rejected"
			active.snapshot.Notice = "JumpServer command review was rejected."
			active.policyError = model.Errorf("COMMAND_REVIEW_REJECTED", "JumpServer command review was rejected: %s", snippet)
			return &policyAction{finishNow: finishNow}
		}
		if snippet, forbidden := matchForbiddenCommand(text); forbidden {
			active.policyState = "review-rejected"
			active.snapshot.Notice = "JumpServer command review was rejected."
			active.policyError = model.Errorf("COMMAND_REVIEW_REJECTED", "JumpServer command review was rejected: %s", snippet)
			return &policyAction{finishNow: finishNow}
		}
		waitingKeywords := []string{"waiting for the reviewers", "等待审核人", "等待審核人", "レビュー担当者", "esperando", "aguardando", "ожидая"}
		for _, keyword := range waitingKeywords {
			if strings.Contains(lower, strings.ToLower(keyword)) {
				if active.snapshot.Notice == "" || !strings.Contains(active.snapshot.Notice, "waiting for reviewer") {
					active.snapshot.Notice = "JumpServer command review submitted; waiting for reviewer approval. Use wait/read, or cancel to withdraw."
				}
				return nil
			}
		}
	}
	return nil
}
