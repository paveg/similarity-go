package ast

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"sync"
)

// Function represents a Go function with its metadata and AST representation.
type Function struct {
	Name       string        // Function name
	File       string        // Source file path
	StartLine  int           // Starting line number
	EndLine    int           // Ending line number
	AST        *ast.FuncDecl // Original AST node
	Normalized *ast.FuncDecl // Normalized AST for comparison
	hash       string        // Cached structure hash
	signature  string        // Cached function signature
	LineCount  int           // Number of lines in the function
	Suppressed bool          // Doc comment has the //similarity:ignore directive
	mu         sync.RWMutex  // Protects cached fields (hash, signature)

	normalizeOnce sync.Once // Builds Normalized from AST once, safely across goroutines
}

// GetSignature returns the function signature as a string.
// The signature is cached after first computation.
func (f *Function) GetSignature() string {
	f.mu.RLock()
	if f.signature != "" {
		sig := f.signature
		f.mu.RUnlock()
		return sig
	}
	f.mu.RUnlock()

	f.mu.Lock()
	defer f.mu.Unlock()

	// Double-check after acquiring write lock
	if f.signature != "" {
		return f.signature
	}

	f.signature = f.computeSignature()
	return f.signature
}

// computeSignature computes the function signature without locking.
// Should only be called when holding the write lock.
func (f *Function) computeSignature() string {
	if f.AST == nil || f.AST.Type == nil {
		return "func()"
	}

	var buf bytes.Buffer
	if err := format.Node(&buf, token.NewFileSet(), f.AST.Type); err != nil {
		return "func()"
	}

	return buf.String()
}

// GetSource returns the complete source code of the function.
func (f *Function) GetSource() (string, error) {
	if f.AST == nil {
		return "", nil
	}

	var buf bytes.Buffer

	err := format.Node(&buf, token.NewFileSet(), f.AST)
	if err != nil {
		return "", err
	}

	return buf.String(), nil
}

// IsValid checks if the function meets the minimum requirements for analysis.
// It must have a non-nil body and meet the minimum line count.
func (f *Function) IsValid(minLines int) bool {
	// Check if function has a body (not an interface method declaration)
	if f.AST == nil || f.AST.Body == nil {
		return false
	}

	// Check minimum line count
	if f.LineCount < minLines {
		return false
	}

	return true
}

// Hash returns a structural hash of the function for quick comparison.
func (f *Function) Hash() string {
	f.mu.RLock()
	if f.hash != "" {
		h := f.hash
		f.mu.RUnlock()
		return h
	}
	f.mu.RUnlock()

	f.mu.Lock()
	defer f.mu.Unlock()

	// Double-check after acquiring write lock
	if f.hash != "" {
		return f.hash
	}

	// Ensure signature is computed first
	if f.signature == "" {
		f.signature = f.computeSignature()
	}

	if f.AST == nil {
		// Include function name in hash even for nil AST
		hashComponents := []string{
			f.Name,
			f.signature,
			fmt.Sprintf("lines:%d-%d", f.StartLine, f.EndLine),
			fmt.Sprintf("count:%d", f.LineCount),
			"nil_ast",
		}

		combined := fmt.Sprintf("%v", hashComponents)
		hasher := sha256.New()
		hasher.Write([]byte(combined))
		f.hash = hex.EncodeToString(hasher.Sum(nil))[:16]

		return f.hash
	}

	// Create a structural hash based on function signature and basic structure
	hashComponents := []string{
		f.Name,
		f.signature,
		fmt.Sprintf("lines:%d-%d", f.StartLine, f.EndLine),
		fmt.Sprintf("count:%d", f.LineCount),
	}

	// Add body structure if available
	if f.AST.Body != nil {
		hashComponents = append(hashComponents, fmt.Sprintf("stmts:%d", len(f.AST.Body.List)))
	}

	// Combine all components and create SHA256 hash
	combined := fmt.Sprintf("%v", hashComponents)
	hasher := sha256.New()
	hasher.Write([]byte(combined))
	f.hash = hex.EncodeToString(hasher.Sum(nil))[:16] // Use first 16 chars for readability

	return f.hash
}

// Normalize returns a normalized version of the function for comparison.
// Normalization removes variable names, literal values, and other non-structural elements
// while preserving the essential structure for similarity comparison.
func (f *Function) Normalize() *Function {
	if f.AST == nil && f.Normalized == nil {
		return f
	}

	// Normalizing copies and rewrites the whole AST, and every comparison asks for it, so
	// build it once per function. A Normalized set beforehand is used as is.
	f.normalizeOnce.Do(func() {
		if f.Normalized == nil {
			normalizedAST := f.deepCopyFuncDecl(f.AST)
			f.normalizeNode(normalizedAST)
			f.Normalized = normalizedAST
		}
	})

	// Return a new Function without modifying the original's AST
	return &Function{
		Name:       f.Name,
		File:       f.File,
		StartLine:  f.StartLine,
		EndLine:    f.EndLine,
		AST:        f.Normalized,
		Normalized: f.Normalized,
		LineCount:  f.LineCount,
	}
}

// DeepCopy creates a deep copy of the Function with an independent AST.
func (f *Function) DeepCopy() *Function {
	if f == nil {
		return nil
	}

	// Create new function with deep copied AST
	copied := &Function{
		Name:      f.Name,
		File:      f.File,
		StartLine: f.StartLine,
		EndLine:   f.EndLine,
		AST:       nil,
		LineCount: f.LineCount,
		// Don't copy Normalized field - let normalization happen independently
	}

	// Deep copy AST if it exists
	if f.AST != nil {
		copied.AST = f.deepCopyFuncDecl(f.AST)
	}

	return copied
}

// deepCopyFuncDecl creates a deep copy of a FuncDecl, signature included, that shares no
// node with the original, so normalizing the copy leaves the original untouched.
func (f *Function) deepCopyFuncDecl(original *ast.FuncDecl) *ast.FuncDecl {
	if original == nil {
		return nil
	}

	return cloneNode(original)
}

// normalizeNode recursively normalizes AST nodes by replacing variable names
// and literal values with standardized placeholders.
func (f *Function) normalizeNode(node ast.Node) {
	if node == nil {
		return
	}

	ast.Inspect(node, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Ident:
			// Replace variable names with normalized placeholders
			if node.Obj != nil {
				switch node.Obj.Kind {
				case ast.Var:
					node.Name = "VAR"
				case ast.Con:
					node.Name = "CONST"
				case ast.Fun:
					node.Name = "FUNC"
				case ast.Typ:
					node.Name = "TYPE"
				case ast.Bad, ast.Pkg, ast.Lbl:
					// Leave these types unchanged
				}
			} else if !f.isBuiltinIdentifier(node.Name) {
				// Only normalize non-builtin identifiers
				node.Name = "ID"
			}

		case *ast.BasicLit:
			// Normalize literal values to their types
			// Only normalize basic literal tokens, leave others unchanged
			//nolint:exhaustive // We only want to handle literal types, not all token types
			switch node.Kind {
			case token.INT:
				node.Value = "0"
			case token.FLOAT:
				node.Value = "0.0"
			case token.STRING:
				node.Value = `""`
			case token.CHAR:
				node.Value = `'_'`
			case token.IMAG:
				node.Value = "0i"
			}
		}
		return true
	})
}

// isBuiltinIdentifier checks if an identifier is a Go builtin.
func (f *Function) isBuiltinIdentifier(name string) bool {
	builtins := map[string]bool{
		// Go builtin types
		"bool": true, "byte": true, "complex64": true, "complex128": true,
		"error": true, "float32": true, "float64": true, "int": true,
		"int8": true, "int16": true, "int32": true, "int64": true,
		"rune": true, "string": true, "uint": true, "uint8": true,
		"uint16": true, "uint32": true, "uint64": true, "uintptr": true,

		// Go builtin functions
		"append": true, "cap": true, "close": true, "complex": true,
		"copy": true, "delete": true, "imag": true, "len": true,
		"make": true, "new": true, "panic": true, "print": true,
		"println": true, "real": true, "recover": true,

		// Go constants
		"true": true, "false": true, "iota": true, "nil": true,
	}

	return builtins[name]
}
