package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func main() {
	s := server.NewMCPServer("File Tools", "1.0.0",
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(true, true),
	)

	// Add file listing tool
	s.AddTool(
		mcp.NewTool("list_files",
			mcp.WithDescription("List files in a directory"),
			mcp.WithString("path",
				mcp.Required(),
				mcp.Description("Directory path to list"),
			),
			mcp.WithBoolean("recursive",
				mcp.DefaultBool(false),
				mcp.Description("List files recursively"),
			),
		),
		handleListFiles,
	)

	// Add file content resource
	s.AddResource(
		mcp.NewResource(
			"file://{path}",
			"File Content",
			mcp.WithResourceDescription("Read file contents"),
			mcp.WithMIMEType("text/plain"),
		),
		handleFileContent,
	)

	// Start STDIO server
	if err := server.ServeStdio(s); err != nil {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
		os.Exit(1)
	}
}

func handleListFiles(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	recursive, err := req.RequireBool("recursive")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// Security: validate path
	if !isValidPath(path) {
		return mcp.NewToolResultError(fmt.Sprintf("invalid path: %s", path)), nil
	}

	files, err := listFiles(path, recursive)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to list files: %v", err)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf(`{"path":"%s","files":%v,"count":%d,"recursive":%t}`,
		path, files, len(files), recursive)), nil
}

func handleFileContent(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	// Extract path from URI: "file:///path/to/file" -> "/path/to/file"
	path := extractPathFromURI(req.Params.URI)

	if !isValidPath(path) {
		return nil, fmt.Errorf("invalid path: %s", path)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	return []mcp.ResourceContents{
		mcp.TextResourceContents{
			URI:      req.Params.URI,
			MIMEType: detectMIMEType(path),
			Text:     string(content),
		},
	}, nil
}

func isValidPath(path string) bool {
	// Clean the path to resolve any . or .. components
	clean := filepath.Clean(path)

	// Check for directory traversal patterns
	if strings.Contains(clean, "..") {
		return false
	}

	// For absolute paths, ensure they're within a safe base directory
	if filepath.IsAbs(clean) {
		// Define safe base directories (adjust as needed for your use case)
		safeBaseDirs := []string{
			"/tmp",
			"/var/tmp",
			"/home",
			"/Users", // macOS
		}

		// Check if the path starts with any safe base directory
		for _, baseDir := range safeBaseDirs {
			if strings.HasPrefix(clean, baseDir) {
				return true
			}
		}
		return false
	}

	// For relative paths, ensure they don't escape the current directory
	return !strings.HasPrefix(clean, "..")
}

// Helper functions for the examples
func listFiles(path string, recursive bool) ([]string, error) {
	// Placeholder implementation
	return []string{"file1.txt", "file2.txt"}, nil
}

func extractPathFromURI(uri string) string {
	// Extract path from URI: "file:///path/to/file" -> "/path/to/file"
	if strings.HasPrefix(uri, "file://") {
		return strings.TrimPrefix(uri, "file://")
	}
	return uri
}

func detectMIMEType(path string) string {
	// Simple MIME type detection based on extension
	ext := filepath.Ext(path)
	switch ext {
	case ".txt":
		return "text/plain"
	case ".json":
		return "application/json"
	case ".html":
		return "text/html"
	default:
		return "application/octet-stream"
	}
}
