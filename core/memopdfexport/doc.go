// Package memopdfexport renders filtered, access-scoped memo collections as
// PDF review documents. It sits below the HTTP transport: the API service
// resolves the caller and their read scope, this package parses and validates
// the filter, performs the bounded read, and assembles a document that the
// internal/memopdf writer serializes.
package memopdfexport
