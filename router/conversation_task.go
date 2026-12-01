package router

import (
	"regexp"
	"strings"
)

var conversationTaskPrefix = regexp.MustCompile(`^(?:(?:请你|请|麻烦|那你|你|帮我|给我|直接|先|再|能否|能不能|可以|我想让你|我需要你)\s*|(?:please|can you|could you|would you)\s+)+`)
var conversationTaskClauses = regexp.MustCompile(`(?:然后|之后|接着|并且|同时|并|[,，;；。\r\n]|\bthen\b|\band\b)`)
var conversationTaskQuoted = regexp.MustCompile(`"[^"\r\n]*"|'[^'\r\n]*'|“[^”\r\n]*”|‘[^’\r\n]*’`)
var conversationTaskObject = regexp.MustCompile(`^(?:把|将|对|给)(?:[^，。；\r\n]{0,80}?)(审查|审计|评审|制定计划|实施计划|实现计划|实现|修复|优化|改代码|设计|排查|调查|分析|测试|验证|复现)`)

// shortcut: only explicit imperative phrasing is recognized; expand when real missed requests are identified.
var conversationTaskActions = []struct {
	duty    string
	pattern *regexp.Regexp
}{
	{"code_review", regexp.MustCompile(`^(?:审查|审计|评审|做(?:一次)?(?:代码)?审查|review\b|audit\b)`)},
	{"implementation_plan", regexp.MustCompile(`^(?:制定(?:一个)?(?:实施|实现)?计划|实施计划|实现计划|plan\b)`)},
	{"implementation", regexp.MustCompile(`^(?:实现|修复|改代码|优化|编写代码|implement\b|fix\b|refactor\b)`)},
	{"design", regexp.MustCompile(`^(?:设计|design\b)`)},
	{"investigation", regexp.MustCompile(`^(?:排查|调查|分析|查清楚|为什么|investigate\b|diagnose\b|debug\b)`)},
	{"validation", regexp.MustCompile(`^(?:运行(?:单元)?测试|测试|验证|复现|run tests?\b|test\b|validate\b|benchmark\b)`)},
}

func conversationTaskDuty(content string) string {
	if len(content) > 8192 {
		content = content[:8192]
	}
	if index := strings.Index(content, "<EnvironmentContext>"); index >= 0 {
		content = content[:index]
	}
	if index := strings.Index(content, "```"); index >= 0 {
		content = content[:index]
	}
	var unquoted []string
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), ">") {
			unquoted = append(unquoted, line)
		}
	}
	content = strings.ToLower(conversationTaskQuoted.ReplaceAllString(strings.Join(unquoted, "\n"), ""))
	duty := ""
	for _, clause := range conversationTaskClauses.Split(content, -1) {
		clause = strings.TrimSpace(clause)
		clause = conversationTaskPrefix.ReplaceAllString(clause, "")
		clause = strings.TrimSpace(clause)
		if strings.HasPrefix(clause, "不要") || strings.HasPrefix(clause, "无需") || strings.HasPrefix(clause, "不需要") ||
			strings.HasPrefix(clause, "don't") || strings.HasPrefix(clause, "do not") {
			continue
		}
		if object := conversationTaskObject.FindStringSubmatch(clause); len(object) > 1 {
			clause = object[1]
		}
		for _, rule := range conversationTaskActions {
			if rule.pattern.MatchString(clause) {
				if duty != "" && duty != rule.duty {
					return ""
				}
				duty = rule.duty
				break
			}
		}
	}
	return duty
}
