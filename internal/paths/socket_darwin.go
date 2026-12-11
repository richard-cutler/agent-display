package paths

// MaxSocketPath is the longest path a Unix socket can be bound or dialled
// at (sun_path is 104 bytes including the terminating NUL).
const MaxSocketPath = 103
