package a2aserver

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/skill"
	"github.com/speed2exe/ag/tool"
)

// buildAgentCards constructs the public and optional authenticated extended
// AgentCard from server settings, loaded SKILL.md definitions, tools, active
// transport endpoints, and optional JSON override files.
func buildAgentCards(
	s *setting.Settings,
	skills *skill.Skills,
	tools []*tool.Tool,
	httpBaseURL string,
	grpcTarget string,
	auth authConfig,
) (publicCard *a2a.AgentCard, extendedCard *a2a.AgentCard, err error) {
	interfaces := buildInterfaces(httpBaseURL, grpcTarget, s.A2aServerCompatV0)
	cardSkills := skillsFromLoaded(skills)
	if len(cardSkills) == 0 {
		cardSkills = []a2a.AgentSkill{{
			ID:          "general",
			Name:        s.A2aServerName,
			Description: s.A2aServerDescription,
			Tags:        []string{"general", "assistant", "coding"},
		}}
	}

	if s.A2aServerExtendedCardPath != "" && !auth.enabled() {
		return nil, nil, errors.New("extended agent card requires authentication (--a2a-bearer-token or --a2a-api-key)")
	}

	var toolNames []string
	if s.A2aServerExtendedCardPath == "" && auth.enabled() {
		for _, t := range tools {
			if t != nil && t.Name != requestInputToolName {
				toolNames = append(toolNames, t.Name)
			}
		}
		slices.Sort(toolNames)
	}

	hasExtended := s.A2aServerExtendedCardPath != "" || len(toolNames) > 0
	secSchemes, secReqs := auth.security()

	publicCard = &a2a.AgentCard{
		Name:                 s.A2aServerName,
		Description:          s.A2aServerDescription,
		Version:              s.A2aServerVersion,
		SupportedInterfaces:  interfaces,
		DefaultInputModes:    []string{"text/plain", "text/markdown", "application/json", "application/octet-stream"},
		DefaultOutputModes:   []string{"text/plain", "text/markdown", "application/json"},
		Skills:               cardSkills,
		SecuritySchemes:      secSchemes,
		SecurityRequirements: secReqs,
		Capabilities: a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: true,
			ExtendedAgentCard: hasExtended,
		},
	}

	if err := applyCardOverride(publicCard, s.A2aServerCardPath, "agent card"); err != nil {
		return nil, nil, err
	}

	if hasExtended {
		extendedCard = new(*publicCard)
		if s.A2aServerExtendedCardPath != "" {
			if err := applyCardOverride(extendedCard, s.A2aServerExtendedCardPath, "extended agent card"); err != nil {
				return nil, nil, err
			}
		} else {
			extendedCard.Skills = append(slices.Clone(publicCard.Skills), a2a.AgentSkill{
				ID:          "agent_tools",
				Name:        "Agent Tools",
				Description: "Authenticated tool capabilities available to this agent: " + strings.Join(toolNames, ", "),
				Tags:        []string{"tools", "authenticated"},
			})
		}
	}

	return publicCard, extendedCard, nil
}

var cardParser = a2av0.NewAgentCardParser()

func applyCardOverride(dst *a2a.AgentCard, path, label string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	var override *a2a.AgentCard
	if err == nil {
		override, err = cardParser(data)
	}
	if err != nil {
		return fmt.Errorf("failed to load %s from %s: %w", label, path, err)
	}
	dst.Name = cmp.Or(override.Name, dst.Name)
	dst.Description = cmp.Or(override.Description, dst.Description)
	dst.Version = cmp.Or(override.Version, dst.Version)
	dst.Provider = cmp.Or(override.Provider, dst.Provider)
	dst.IconURL = cmp.Or(override.IconURL, dst.IconURL)
	dst.DocumentationURL = cmp.Or(override.DocumentationURL, dst.DocumentationURL)
	replaceSlice(&dst.DefaultInputModes, override.DefaultInputModes)
	replaceSlice(&dst.DefaultOutputModes, override.DefaultOutputModes)
	replaceSlice(&dst.Skills, override.Skills)
	replaceSlice(&dst.SupportedInterfaces, override.SupportedInterfaces)
	if len(override.SecuritySchemes) > 0 {
		dst.SecuritySchemes = override.SecuritySchemes
	}
	replaceSlice(&dst.SecurityRequirements, override.SecurityRequirements)
	replaceSlice(&dst.Signatures, override.Signatures)
	replaceSlice(&dst.Capabilities.Extensions, override.Capabilities.Extensions)
	return nil
}

func buildInterfaces(httpBaseURL, grpcTarget string, compatV0 bool) []*a2a.AgentInterface {
	var ifaces []*a2a.AgentInterface
	appendSet := func(jsonRPCPath string, version a2a.ProtocolVersion) {
		ifaces = append(ifaces,
			&a2a.AgentInterface{URL: httpBaseURL + jsonRPCPath, ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: version},
			&a2a.AgentInterface{URL: httpBaseURL, ProtocolBinding: a2a.TransportProtocolHTTPJSON, ProtocolVersion: version},
		)
		if grpcTarget != "" {
			ifaces = append(ifaces, &a2a.AgentInterface{URL: grpcTarget, ProtocolBinding: a2a.TransportProtocolGRPC, ProtocolVersion: version})
		}
	}
	appendSet(pathJSONRPC, a2a.Version)
	if compatV0 {
		appendSet(pathV0JSONRPC, a2av0.Version)
	}
	return ifaces
}

func replaceSlice[S ~[]E, E any](dst *S, src S) {
	if len(src) > 0 {
		*dst = src
	}
}

func skillsFromLoaded(skills *skill.Skills) []a2a.AgentSkill {
	list := skills.Sorted()
	if len(list) == 0 {
		return nil
	}

	usedIDs := make(map[string]bool, len(list))
	out := make([]a2a.AgentSkill, 0, len(list))
	for _, sk := range list {
		name := cmp.Or(frontmatterString(sk.Frontmatter, "name"), filepath.Base(filepath.Dir(sk.FilePath)))
		desc := cmp.Or(frontmatterString(sk.Frontmatter, "description"), fmt.Sprintf("Execute the %s skill", name))

		baseID := cmp.Or(slugify(name), "skill")
		id := baseID
		for suffix := 2; usedIDs[id]; suffix++ {
			id = fmt.Sprintf("%s-%d", baseID, suffix)
		}
		usedIDs[id] = true

		tags := frontmatterStringSlice(sk.Frontmatter, "tags")
		if category := frontmatterString(sk.Frontmatter, "category"); category != "" && !slices.Contains(tags, category) {
			tags = append(tags, category)
		}
		if len(tags) == 0 {
			tags = []string{"skill"}
		}

		out = append(out, a2a.AgentSkill{
			ID:          id,
			Name:        name,
			Description: desc,
			Tags:        tags,
			Examples:    frontmatterStringSlice(sk.Frontmatter, "examples"),
		})
	}
	return out
}

func frontmatterString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func frontmatterStringSlice(m map[string]any, key string) []string {
	list, _ := m[key].([]any)
	var out []string
	for _, item := range list {
		s, _ := item.(string)
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == ' ':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}
