// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PromptType 标识受管提示词类型（"summary" | "poll" | "qa"）。
type PromptType string

const (
	PromptSummary PromptType = "summary"
	PromptPoll    PromptType = "poll"
	PromptQA      PromptType = "qa"
)

// ErrInvalidPromptType 表示未知的提示词类型。
var ErrInvalidPromptType = errors.New("invalid prompt type")

const summarySpoilerRule = `6. **遮罩格式**：保留原消息的遮罩，用 ` + "`" + `||需隐藏的内容||` + "`" + ` 包裹原本被遮罩或涉及剧透的具体短语。标题、链接和普通事实保持可见。`

const summaryPromptBase = `请按主题归类并高度压缩总结下面的 Telegram 消息。直接输出总结正文，省略前言、备注、解释和后语。

压缩与整理规则：
1. **按主题与事件整合，不要逐条对应**：跨消息提炼，将同一事件、同一观点或互为补充的多条消息合并为单一要点；直接忽略无实质信息、纯寒暄、情绪宣泄或无信息增量的消息。
2. **只留干货，主动裁剪**：仅保留核心结论、关键事实、核心数据、明确时间/条件及原文表达的不确定性；删去背景铺垫、展开举例、修辞修饰、重复论述和琐碎过程。长消息只提炼结论与关键依据，不复述完整行文。
3. **高密度精简输出**：使用普通 Markdown，以「二级标题（主题）+ 精简无序列表」为主，避免长段落和过深层级。单条要点控制在 1–2 句内，用简洁语言高度概括结果与要点，不照搬原文措辞。
4. **链接嵌入规则**：将对应原消息链接嵌入每条要点的加粗短标题中，格式为 ` + "`" + `- **[短标题](链接)**：要点内容` + "`" + `。多条消息合并为一条时，将主链接嵌入加粗短标题，其余关键出处可直接嵌入句中对应短语（如 [补充数据](链接)），不单独罗列链接；无明确对应链接时直接用加粗文字。省略单独列出的链接、Source/来源/出处字段、来源署名和 Tags/标签。
5. **严守事实边界**：忠于原文，保留限定条件与不确定性；禁止添加、推测、外推或补全原文没有的信息。
`

const defaultSummaryPrompt = summaryPromptBase + summarySpoilerRule

const legacyDefaultSummaryPrompt = `请按主题归类并总结下面的 Telegram 消息。直接输出总结正文，省略前言、备注、解释和后语。

使用普通 Markdown，按内容组织标题、列表和段落。提炼每条有实质信息的消息的核心内容，合并重复信息，保留关键事实、数据、时间、条件和原文中的不确定性。

把与每条内容对应的原消息链接嵌入该条标题，例如 [标题](链接)。没有可确认的对应链接时，标题直接用文字。省略单独列出的链接、Source/来源/出处字段、来源署名和 Tags/标签。

用简洁的语言重述要点，忠于原文。禁止添加、推测或补全原文没有的信息。`

// defaultPollPrompt 对齐 core/config.py:DEFAULT_POLL_PROMPT 与 core/infrastructure/utils/constants.py:80-97。
const defaultPollPrompt = `根据以下内容生成一个有趣的单选投票。
1. **趣味性**：题目和选项要幽默、有梗，具有互动性，避免平铺直叙。
2. **双语要求**：整体内容中文在上，英文在下。在 JSON 字段内部，中文与英文之间使用 " / " 分隔。
3. **输出格式**：仅输出标准的 JSON 格式，严禁包含任何前言、解释或 Markdown 代码块标识符。
4. **JSON 结构**：
{{
  "question": "中文题目 / English Question",
  "options": [
    "中文选项1 / English Option 1",
    "中文选项2 / English Option 2",
    "中文选项3 / English Option 3",
    "中文选项4 / English Option 4"
  ]
}}

# Input Content
{summary_text}
`

// DefaultSummaryPrompt 返回内置默认总结提示词。
func DefaultSummaryPrompt() string { return defaultSummaryPrompt }

// SummaryPromptWithSpoiler applies the formatting convention to saved templates
// without replacing the author's content.
func SummaryPromptWithSpoiler(prompt string) string {
	prompt = promptWithDefault(PromptSummary, prompt, defaultSummaryPrompt)
	if strings.Contains(prompt, summarySpoilerRule) {
		return prompt
	}
	return strings.TrimRight(prompt, "\r\n") + "\n\n" + strings.TrimPrefix(summarySpoilerRule, "6. ")
}

// DefaultPollPrompt 返回内置默认投票生成提示词。
func DefaultPollPrompt() string { return defaultPollPrompt }

// DefaultPrompt 返回指定类型的内置默认提示词。
func DefaultPrompt(kind PromptType) (string, error) {
	switch normalizePromptType(kind) {
	case PromptSummary:
		return defaultSummaryPrompt, nil
	case PromptPoll:
		return defaultPollPrompt, nil
	case PromptQA:
		return DefaultQAPersona(), nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidPromptType, kind)
	}
}

func normalizePromptType(kind PromptType) PromptType {
	if kind == "qa_persona" {
		return PromptQA
	}
	return kind
}

// PromptFilePath 返回指定类型提示词文件在当前 Config 数据目录下的路径。
func (c *Config) PromptFilePath(kind PromptType) (string, error) {
	name, err := promptFileName(kind)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.DataDirectory(), name), nil
}

func promptFileName(kind PromptType) (string, error) {
	switch normalizePromptType(kind) {
	case PromptSummary:
		return "prompt.txt", nil
	case PromptPoll:
		return "poll_prompt.txt", nil
	case PromptQA:
		return "qa_persona.txt", nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidPromptType, kind)
	}
}

// GetPrompt 读取指定类型的提示词内容（文件不存在时自动写入默认提示词并返回默认值，
// 对齐 prompt_manager.py、poll_prompt_manager.py 与 persona.go）。
func (c *Config) GetPrompt(kind PromptType) (string, error) {
	canonicalKind := normalizePromptType(kind)
	def, err := DefaultPrompt(canonicalKind)
	if err != nil {
		return "", err
	}
	if c.usesSharedPrompts() {
		return sharedPrompt(c.getSnapshot(), canonicalKind, def), nil
	}
	if c.IsSaaSMode() {
		legacy, err := c.legacyPromptForImport(canonicalKind, c.readConfig())
		return promptWithDefault(canonicalKind, legacy, def), err
	}
	path, err := c.PromptFilePath(canonicalKind)
	if err != nil {
		return "", err
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			_ = os.MkdirAll(filepath.Dir(path), 0o755)
			_ = atomicWriteFile(path, []byte(def), 0o644)
			return def, nil
		}
		return def, nil
	}

	trimmed := strings.TrimSpace(string(raw))
	if canonicalKind == PromptSummary {
		return promptWithDefault(canonicalKind, trimmed, def), nil
	}
	if trimmed == "" {
		return def, nil
	}
	if canonicalKind == PromptQA {
		trimmed = migratePersona(trimmed)
	}
	if trimmed == strings.TrimSpace(def) {
		return def, nil
	}
	return trimmed, nil
}

// SavePrompt 原子写入指定类型的提示词内容并发布 PromptChangedEvent。
func (c *Config) SavePrompt(kind PromptType, content string) error {
	canonicalKind := normalizePromptType(kind)
	if c.IsSaaSMode() {
		if _, err := DefaultPrompt(canonicalKind); err != nil {
			return err
		}
		return c.updateDocument(func(doc map[string]any) error {
			setPromptTemplate(doc, canonicalKind, content)
			return nil
		})
	}
	path, err := c.PromptFilePath(canonicalKind)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}
	effective, _ := c.GetPrompt(canonicalKind)
	c.setLastPrompt(canonicalKind, effective)
	c.EventBus().PublishPrompt(context.Background(), PromptChangedEvent{
		PromptType: canonicalKind,
		FilePath:   path,
		Content:    effective,
		Timestamp:  time.Now(),
	})
	return nil
}

func (c *Config) setLastPrompt(kind PromptType, content string) {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	if c.lastPrompts == nil {
		c.lastPrompts = make(map[PromptType]string, 3)
	}
	c.lastPrompts[kind] = content
}

func (c *Config) getLastPrompt(kind PromptType) (string, bool) {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	if c.lastPrompts == nil {
		return "", false
	}
	v, ok := c.lastPrompts[kind]
	return v, ok
}

func (c *Config) peekPromptIfExists(kind PromptType) (string, bool) {
	canonicalKind := normalizePromptType(kind)
	def, err := DefaultPrompt(canonicalKind)
	if err != nil {
		return "", false
	}
	path, err := c.PromptFilePath(canonicalKind)
	if err != nil {
		return "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return def, true
	}
	if canonicalKind == PromptQA {
		trimmed = migratePersona(trimmed)
	}
	if trimmed == strings.TrimSpace(def) {
		return def, true
	}
	return trimmed, true
}

// ResetPrompt 将指定类型的提示词恢复为内置默认值。
func (c *Config) ResetPrompt(kind PromptType) error {
	canonicalKind := normalizePromptType(kind)
	def, err := DefaultPrompt(canonicalKind)
	if err != nil {
		return err
	}
	return c.SavePrompt(canonicalKind, def)
}

// IsDefaultPrompt 判断当前生效提示词是否与内置默认值一致。
func (c *Config) IsDefaultPrompt(kind PromptType) (bool, error) {
	canonicalKind := normalizePromptType(kind)
	def, err := DefaultPrompt(canonicalKind)
	if err != nil {
		return false, err
	}
	cur, err := c.GetPrompt(canonicalKind)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(cur) == strings.TrimSpace(def), nil
}
