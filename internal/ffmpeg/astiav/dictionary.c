#include "dictionary.h"

AVDictionaryEntry* astiavDictionaryIterate(AVDictionary *d)
{
    const int count = av_dict_count(d);
    if (count == 0)
    {
        return NULL;
    }

    AVDictionaryEntry *entrys = malloc(count * sizeof(AVDictionaryEntry));
    if (!entrys) {
        return NULL;
    }

    int index = 0;
    const AVDictionaryEntry *e = NULL;
    while ((e = av_dict_iterate(d, e)) && index < count) {
        entrys[index].key = e->key;
        entrys[index].value = e->value;
        index++;
    }
    return entrys;
}