package server

// Slice 215b keeps the server package free of internal/legacy imports. Integration tests
// that still exercise the legacy stack route their constructors through internal/legacybridge.
