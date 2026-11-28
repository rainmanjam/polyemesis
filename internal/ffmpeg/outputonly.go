package ffmpeg

// outputOnly are options FFmpeg once read before an -i and now refuses there.
// Each did nothing on the input side on every FFmpeg polyemesis supports (the
// floor is MinMajorVersion), so taking one out of an input-side argv changes
// nothing except that a newer FFmpeg starts. Every one of them takes a value.
//
// It is the one list: the engine drops these from stored expert input arguments
// at spawn, the expert API refuses them on the input side, and argvgold.Check
// refuses them before any -i in a golden argv.
var outputOnly = map[string]bool{
	// FFmpeg 9.1 (8d8c3fd81383): "cannot be applied to input url", exit 234.
	// Parsed but unused on the input side since 7.0 (d119ae2fd82a). See
	// RelayConsumerInput for what it did to the relay consumers.
	"-thread_queue_size": true,
}

// IsOutputOnly reports whether FFmpeg refuses flag as an input option.
func IsOutputOnly(flag string) bool { return outputOnly[flag] }

// DropOutputOnly returns argv, an input-side argument list, without its
// output-only options and their values, and the pairs it took out, in order.
// A flag with nothing after it is dropped alone. kept is nil when nothing is
// left.
func DropOutputOnly(argv []string) (kept, dropped []string) {
	for i := 0; i < len(argv); i++ {
		if !outputOnly[argv[i]] {
			kept = append(kept, argv[i])
			continue
		}
		dropped = append(dropped, argv[i])
		if i+1 < len(argv) {
			i++
			dropped = append(dropped, argv[i])
		}
	}
	return kept, dropped
}
