package skills

import _ "embed"

// KnSkillMarker identifies KeepNeuro-managed SKILL.md files (placed below YAML frontmatter).
const KnSkillMarker = "<!-- keepneuro-managed-skill -->"

// KnSkillMD is the canonical, single-source-of-truth SKILL.md for /kn across AI coding assistants.
//
//go:embed kn/SKILL.md
var KnSkillMD []byte
