package main

import (
	"encoding/json"
	"fmt"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/httpapi/dto"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// The public catalog retains legacy authoring examples. The reviewer accepts
// canonical node properties only, so export equivalent examples using function.
func canonicalFunctionCatalog() ([]dto.RuleFunctionResponse, error) {
	catalog := dto.AdaptRuleFunctionCatalog(ast_eval.SupportedFunctionCatalog())
	for index := range catalog {
		var node map[string]any
		if err := json.Unmarshal([]byte(catalog[index].Example), &node); err != nil {
			return nil, fmt.Errorf("decode %s catalog example: %w", catalog[index].Name, err)
		}
		canonicalExampleNode(node)
		example, err := json.Marshal(node)
		if err != nil {
			return nil, fmt.Errorf("encode %s catalog example: %w", catalog[index].Name, err)
		}
		catalog[index].Example = string(example)
	}
	return catalog, nil
}

func canonicalExampleNode(node map[string]any) {
	if _, exists := node["function"]; !exists {
		if name, exists := node["name"]; exists {
			node["function"] = name
		}
	}
	delete(node, "name")
	if children, ok := node["children"].([]any); ok {
		for _, child := range children {
			if child, ok := child.(map[string]any); ok {
				canonicalExampleNode(child)
			}
		}
	}
	if children, ok := node["named_children"].(map[string]any); ok {
		for _, child := range children {
			if child, ok := child.(map[string]any); ok {
				canonicalExampleNode(child)
			}
		}
	}
	// A constant may contain arbitrary objects; its keys are data, not AST.
}
