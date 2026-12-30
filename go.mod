module image-spreader

go 1.27

toolchain go1.27.5

require github.com/Bangoes/Image-spreader/eventscore v0.1.0

// The event core lives in this repository, as a module of its own.
replace github.com/Bangoes/Image-spreader/eventscore => ./eventscore
