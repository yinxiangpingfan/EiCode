package tui

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"eicode/internal/command"
	"eicode/internal/skill"
)

// SetSkills wires discovery into the same registry used by slash dispatch, help and completion.
func (c *ChatApp) SetSkills(catalog *skill.Catalog, reload func() error) {
	c.skills, c.reloadSkills = catalog, reload
	c.refreshSkillCommands(true)
}

func (c *ChatApp) refreshSkillCommands(force bool) {
	if c.skills == nil {
		return
	}
	infos := c.skills.List()
	if !force && slices.Equal(infos, c.skillCommands) {
		return
	}
	reg := command.Builtins(c.commandActions())
	reg.MustRegister(command.Spec{Name: "skill", Mode: command.UI,
		Desc: "查看、停用、重扫或执行 Skill", Usage: "/skill [list|show <name>|off <name>|reload|run <name> [任务]]",
		Run: func(_ command.Env, args any) { c.manageSkill(args.(string)) },
	})
	aliases := make(map[string]string, len(infos))
	var collisions []skill.Info
	for _, info := range infos {
		if _, found := reg.Lookup(info.Name); found {
			collisions = append(collisions, info)
			continue
		}
		c.registerSkillCommand(reg, info.Name, info)
		aliases[info.Name] = info.Name
	}
	for _, info := range collisions {
		alias := "skill_" + info.Name
		if _, found := reg.Lookup(alias); !found {
			c.registerSkillCommand(reg, alias, info)
			aliases[info.Name] = alias
		}
	}
	c.cmds, c.skillCommands, c.skillAliases = reg, infos, aliases
}

func (c *ChatApp) registerSkillCommand(reg *command.Registry, alias string, info skill.Info) {
	reg.MustRegister(command.Spec{Name: alias, Mode: command.UI, Desc: info.Description,
		Usage: "/" + alias + " [任务]",
		Run:   func(_ command.Env, args any) { c.startSkill(info.Name, args.(string)) },
	})
}

func splitSkillArgs(s string) (string, string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

func (c *ChatApp) manageSkill(raw string) {
	verb, tail := splitSkillArgs(raw)
	name, task := splitSkillArgs(tail)
	switch {
	case (verb == "" || verb == "list") && tail == "":
		var report strings.Builder
		report.WriteString("Skill 列表：")
		for _, info := range c.skillCommands {
			entry := "/skill run " + info.Name
			if alias := c.skillAliases[info.Name]; alias != "" {
				entry = "/" + alias
			}
			active := ""
			if c.agent != nil && c.agent.SkillActive(info.Name) {
				active = " · 已激活"
			}
			fmt.Fprintf(&report, "\n%s [%s%s] %s", entry, info.Source, active, info.Description)
		}
		c.notice(report.String())
	case verb == "show" && name != "" && task == "":
		def, err := c.skills.Load(strings.ToLower(name))
		if err != nil {
			c.notice(err.Error())
			return
		}
		allow := "继承"
		if def.AllowedTools != nil {
			allow = strings.Join(def.AllowedTools, ", ")
			if allow == "" {
				allow = "仅系统加载工具"
			}
		}
		model := def.Model
		if model == "" {
			model = "当前会话默认模型"
		}
		c.notice(fmt.Sprintf("%s · %s\n%s\n来源：%s\n模型：%s\n工具：%s\n\n%s", def.Name, def.Source, def.Description, def.Path, model, allow, def.Body))
	case verb == "off" && name != "" && task == "":
		if c.agent != nil && c.agent.DeactivateSkill(strings.ToLower(name)) {
			c.setStatus("已停用 Skill: " + name)
		} else {
			c.setStatus("Skill 未激活: " + name)
		}
	case verb == "reload" && tail == "":
		c.rescanSkills()
	case verb == "run" && name != "":
		c.startSkill(strings.ToLower(name), task)
	default:
		c.notice("用法: /skill [list|show <name>|off <name>|reload|run <name> [任务]]")
	}
}

func (c *ChatApp) rescanSkills() {
	if c.reloadSkills == nil {
		return
	}
	err := c.reloadSkills()
	c.refreshSkillCommands(false)
	if err != nil {
		c.notice("Skill 重扫失败: " + err.Error())
		return
	}
	c.setStatus("已重扫 Skill")
}

func (c *ChatApp) startSkill(name, task string) {
	if _, err := c.skills.Load(name); err != nil {
		c.notice(err.Error())
		return
	}
	text := "/skill run " + name
	if task != "" {
		text += " " + task
	}
	c.sendUserWithSkill(text, name)
}
