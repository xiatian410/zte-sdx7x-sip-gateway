/* Offline: execute the actual capture worker against a fake PAL read function. */
#define main sdx7x_bridge_program_main
#include "../native/sdx7x-audio/sdx7x_audio_bridge.c"
#undef main
#include <assert.h>

static ssize_t first_read;
static int reads;
static ssize_t fake_read(pal_stream_handle_t *h, struct pal_buffer_v1 *pb) {
    (void)h;
    for (size_t i = 0; i < pb->size/2; i++) ((int16_t *)pb->buffer)[i] = 1200;
    return reads++ == 0 ? first_read : -131;
}
static void capture_case(unsigned rate, ssize_t amount, size_t expected) {
    int fds[2];
    assert(pipe(fds) == 0);
    g_stop = 0; reads = 0; first_read = amount;
    struct worker_ctx worker = { .p_read = fake_read, .rate = rate, .out_fd = fds[1] };
    downlink_thread(&worker);
    close(fds[1]);
    int16_t samples[1024];
    ssize_t n = read(fds[0], samples, sizeof(samples));
    assert(n == (ssize_t)expected);
    for (ssize_t i = 0; i < n/2; i++) assert(samples[i] == 1200);
    close(fds[0]);
    assert(reads <= 2);
}
int main(void) {
    capture_case(16000,120,60);
    capture_case(8000,120,120);
    capture_case(16000,1920,960);
    capture_case(8000,960,960);
    capture_case(16000,3,0);
    capture_case(8000,3,0);
    capture_case(16000,1924,0);
    capture_case(8000,964,0);
    capture_case(8000,-131,0);
    puts("PASS 9 actual capture-worker short-read/error cases");
    return 0;
}
