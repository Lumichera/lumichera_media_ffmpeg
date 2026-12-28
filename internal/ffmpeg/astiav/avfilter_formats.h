#include <libavfilter/avfilter.h>
const enum AVPixelFormat* astive_get_filter_formats_pixels(AVFilter* f);
const enum AVSampleFormat* astive_get_filter_formats_samples(AVFilter* f);