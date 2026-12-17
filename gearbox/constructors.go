package gearbox

import "encoding/base64"

// Alias returns a ModelRef naming a Caller alias.
func Alias(name string) ModelRef {
	var m ModelRef
	must(m.FromModelRefAlias(ModelRefAlias{Alias: name}))
	return m
}

// SelectorOption configures a Selector.
type SelectorOption func(*ModelRefSelector)

// SelectorVersion sets the selector's version. An empty value leaves it unset.
func SelectorVersion(version string) SelectorOption {
	return func(s *ModelRefSelector) {
		if version != "" {
			s.Version = &version
		}
	}
}

// SelectorProvider sets the selector's provider. An empty value leaves it unset.
func SelectorProvider(provider string) SelectorOption {
	return func(s *ModelRefSelector) {
		if provider != "" {
			s.Provider = &provider
		}
	}
}

// Selector returns a ModelRef naming a family, with optional version and
// provider.
func Selector(family string, opts ...SelectorOption) ModelRef {
	s := ModelRefSelector{Family: family}
	for _, opt := range opts {
		if opt != nil {
			opt(&s)
		}
	}
	var m ModelRef
	must(m.FromModelRefSelector(s))
	return m
}

// Deployment returns a ModelRef naming an explicit Deployment.
func Deployment(id string) ModelRef {
	var m ModelRef
	must(m.FromModelRefDeployment(ModelRefDeployment{Deployment: id}))
	return m
}

// ThinkingBudget returns a thinking value with a token budget.
func ThinkingBudget(tokens int) CallRequestThinking {
	var t CallRequestThinking
	must(t.FromCallRequestThinkingBudgetTokens(CallRequestThinkingBudgetTokens{BudgetTokens: tokens}))
	return t
}

// ThinkingEffort returns a thinking value with a named effort.
func ThinkingEffort(effort CallRequestThinkingEffortValue) CallRequestThinking {
	var t CallRequestThinking
	must(t.FromCallRequestThinkingEffort(CallRequestThinkingEffort{Effort: effort}))
	return t
}

// ToolChoiceMode returns a tool choice of auto, any or none.
func ToolChoiceMode(mode CallRequestToolChoiceMode) CallRequestToolChoice {
	var t CallRequestToolChoice
	must(t.FromCallRequestToolChoiceMode(mode))
	return t
}

// ToolChoiceName returns a tool choice naming one tool.
func ToolChoiceName(name string) CallRequestToolChoice {
	var t CallRequestToolChoice
	must(t.FromCallRequestToolChoiceName(CallRequestToolChoiceName{Name: name}))
	return t
}

// Base64Source returns a base64 media source carrying data.
func Base64Source(mediaType string, data []byte) MediaSource {
	encoded := base64.StdEncoding.EncodeToString(data)
	return MediaSource{
		Type:      MediaSourceTypeBase64,
		MediaType: mediaType,
		Data:      &encoded,
	}
}

// S3Source returns an S3 media source for uri. Set VersionId on the returned
// value to pin an object version.
func S3Source(mediaType, uri string) MediaSource {
	return MediaSource{
		Type:      MediaSourceTypeS3,
		MediaType: mediaType,
		Uri:       &uri,
	}
}

// ImageBlock returns an image block carrying src.
func ImageBlock(src MediaSource) ContentBlock {
	return ContentBlock{Type: ContentBlockTypeImage, Source: &src}
}

// DocumentBlock returns a document block carrying src.
func DocumentBlock(src MediaSource) ContentBlock {
	return ContentBlock{Type: ContentBlockTypeDocument, Source: &src}
}

func must(err error) {
	if err != nil {
		panic("gearbox: " + err.Error())
	}
}
