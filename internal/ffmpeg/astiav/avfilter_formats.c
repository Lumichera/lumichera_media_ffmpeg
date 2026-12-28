#include "avfilter_formats.h"


const enum AVPixelFormat* astive_get_filter_formats_pixels(AVFilter* f){
    return f->formats.pixels_list;
}

const enum AVSampleFormat* astive_get_filter_formats_samples(AVFilter* f){
    return f->formats.samples_list;
}