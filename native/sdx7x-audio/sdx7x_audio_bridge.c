/*
 * sdx7x_audio_bridge.c
 *
 * Native Qualcomm SDX75 (ZTE TopFlow MU5252) AudioReach PAL PCM bridge
 * for zte_sdx7x-sip-gateway.
 *
 * Protocol with parent Go daemon:
 *   - stderr: emits "READY\n" once VOICE_CALL + VOICE_CALL_RECORD (downlink) +
 *             VOICE_CALL_MUSIC (uplink) streams are started, or "ERR:<reason>\n"
 *             on fatal failure.
 *   - stdin : raw 16-bit signed LE mono 8000 Hz PCM (uplink -> modem).
 *   - stdout: raw 16-bit signed LE mono 8000 Hz PCM (downlink <- modem).
 *
 * Uses dlopen() for libpal.so so it builds cleanly without proprietary vendor
 * headers. The struct layouts match the live TopFlow SDX75 libpal.so ABI
 * verified against Stream::create (sizeof(pal_device)=220, in_media_config
 * offset=56, PAL_DEVICE_IN_HANDSET_MIC=19).
 */

#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

#define PAL_MAX_CHANNELS_SUPPORTED 64
#define DEVICE_NAME_MAX_SIZE       128

#define PAL_AUDIO_FMT_PCM_S16_LE   1
#define PAL_CHMAP_CHANNEL_C        3

#define PAL_AUDIO_OUTPUT           1
#define PAL_AUDIO_INPUT            2
#define PAL_AUDIO_INPUT_OUTPUT     3

#define PAL_STREAM_VOICE_CALL_MUSIC  7
#define PAL_STREAM_VOICE_CALL_RECORD 11
#define PAL_STREAM_VOICE_CALL        14

#define PAL_DEVICE_OUT_SPEAKER     3
#define PAL_DEVICE_IN_SPEAKER_MIC  20 /* PAL_DEVICE_IN_MIN (18) + 2 (sidetone OFF) */

#define INCALL_RECORD_VOICE_DOWNLINK 2

#define VSID_VOICEMMODE1           0x11C05000U
#define VSID_VOICEMMODE2           0x11DC5000U

typedef uint64_t pal_stream_handle_t;
typedef int32_t (*pal_stream_callback)(pal_stream_handle_t *stream_handle,
                                       uint32_t event_id, uint32_t *event_data,
                                       uint32_t event_size, uint64_t cookie);

struct pal_channel_info {
    uint16_t channels;
    uint8_t ch_map[PAL_MAX_CHANNELS_SUPPORTED];
};

struct pal_media_config {
    uint32_t sample_rate;
    uint32_t bit_width;
    uint32_t aud_fmt_id;
    struct pal_channel_info ch_info;
};

struct pal_usb_device_address {
    int card_id;
    int device_num;
};

struct pal_device_v1 {
    uint32_t id;
    struct pal_media_config config;
    struct pal_usb_device_address address;
    char custom_key[DEVICE_NAME_MAX_SIZE];
};

struct pal_stream_info_v1 {
    int64_t version;
    int64_t size;
    int64_t duration_us;
    bool has_video;
    bool is_streaming;
    int32_t loopback_type;
    int32_t tx_proxy_type;
    int32_t haptics_type;
};

struct pal_voice_record_info {
    int64_t version;
    int64_t size;
    uint32_t record_direction;
};

struct pal_voice_call_info {
    uint32_t VSID;
    uint32_t tty_mode;
};

typedef union {
    struct pal_stream_info_v1 opt_stream_info;
    struct pal_voice_record_info voice_rec_info;
    struct pal_voice_call_info voice_call_info;
} pal_stream_info_v1_t;

struct pal_stream_attributes_v1 {
    uint32_t type;
    pal_stream_info_v1_t info;
    uint32_t flags;
    uint32_t direction;
    struct pal_media_config in_media_config;
    struct pal_media_config out_media_config;
};

struct pal_buffer_v1 {
    uint8_t *buffer;
    size_t size;
    size_t offset;
    struct timespec *ts;
    uint32_t flags;
    size_t metadata_size;
    uint8_t *metadata;
    int alloc_handle;
    uint32_t alloc_size;
    uint32_t alloc_offset;
    uint64_t frame_index;
};

_Static_assert(sizeof(struct pal_media_config) == 80, "pal_media_config ABI mismatch");
_Static_assert(sizeof(struct pal_device_v1) == 220, "pal_device_v1 ABI mismatch");
_Static_assert(offsetof(struct pal_stream_attributes_v1, in_media_config) == 56, "in_media_config offset mismatch");
_Static_assert(sizeof(struct pal_stream_attributes_v1) == 216, "pal_stream_attributes_v1 ABI mismatch");

struct pal_channel_vol_kv {
    uint32_t channel_mask;
    float vol;
};

struct pal_volume_data {
    uint32_t no_of_volpair;
    struct pal_channel_vol_kv volume_pair[1];
};

typedef int32_t (*pal_init_fn)(void);
typedef int32_t (*pal_stream_open_fn)(struct pal_stream_attributes_v1 *, uint32_t,
                                      struct pal_device_v1 *, uint32_t, void *,
                                      pal_stream_callback, uint64_t,
                                      pal_stream_handle_t **);
typedef int32_t (*pal_stream_start_fn)(pal_stream_handle_t *);
typedef int32_t (*pal_stream_stop_fn)(pal_stream_handle_t *);
typedef int32_t (*pal_stream_close_fn)(pal_stream_handle_t *);
typedef int32_t (*pal_stream_set_volume_fn)(pal_stream_handle_t *, struct pal_volume_data *);
typedef ssize_t (*pal_stream_read_fn)(pal_stream_handle_t *, struct pal_buffer_v1 *);
typedef ssize_t (*pal_stream_write_fn)(pal_stream_handle_t *, struct pal_buffer_v1 *);

static volatile sig_atomic_t g_stop = 0;

static void on_signal(int sig) {
    (void)sig;
    g_stop = 1;
}

static ssize_t read_full(int fd, void *buf, size_t n) {
    uint8_t *p = (uint8_t *)buf;
    size_t got = 0;
    while (got < n && !g_stop) {
        ssize_t r = read(fd, p + got, n - got);
        if (r == 0) return 0;
        if (r < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        got += (size_t)r;
    }
    return (ssize_t)got;
}

static ssize_t write_full(int fd, const void *buf, size_t n) {
    const uint8_t *p = (const uint8_t *)buf;
    size_t sent = 0;
    while (sent < n && !g_stop) {
        ssize_t w = write(fd, p + sent, n - sent);
        if (w <= 0) {
            if (w < 0 && errno == EINTR) continue;
            return -1;
        }
        sent += (size_t)w;
    }
    return (ssize_t)sent;
}

struct worker_ctx {
    pal_stream_handle_t *stream;
    pal_stream_write_fn p_write;
    pal_stream_read_fn p_read;
    unsigned int rate;
    int out_fd;
};

static void *uplink_thread(void *arg) {
    struct worker_ctx *w = (struct worker_ctx *)arg;
    /* AGM VOICE_CALL_MUSIC configures Playback sess buf_sz=1024 bytes (64ms @ 8kHz).
     * Accumulate 1024 bytes from the 8kHz stdin stream before each pal_stream_write. */
    int16_t in8k[512];
    int16_t out16k[1024];
    struct pal_buffer_v1 pb;
    while (!g_stop) {
        ssize_t r = read_full(STDIN_FILENO, in8k, sizeof(in8k));
        if (r <= 0) break;
        memset(&pb, 0, sizeof(pb));
        if (w->rate == 16000) {
            for (int i = 0; i < 512; i++) {
                int16_t cur = in8k[i];
                int16_t nxt = (i + 1 < 512) ? in8k[i + 1] : cur;
                out16k[i * 2] = cur;
                out16k[i * 2 + 1] = (int16_t)(((int32_t)cur + (int32_t)nxt) / 2);
            }
            pb.buffer = (uint8_t *)out16k;
            pb.size = sizeof(out16k);
        } else {
            pb.buffer = (uint8_t *)in8k;
            pb.size = sizeof(in8k);
        }
        if (w->p_write(w->stream, &pb) < 0) break;
    }
    g_stop = 1;
    return NULL;
}

static void *downlink_thread(void *arg) {
    struct worker_ctx *w = (struct worker_ctx *)arg;
    /* AGM VOICE_CALL_RECORD configures Capture sess buf_sz=960 bytes (60ms @ 8kHz).
     * Reading < 960 bytes causes AGM graph_read to return size_read=0 immediately. */
    int16_t in16k[960];
    int16_t out8k[480];
    struct pal_buffer_v1 pb;
    while (!g_stop) {
        memset(&pb, 0, sizeof(pb));
        if (w->rate == 16000) {
            pb.buffer = (uint8_t *)in16k;
            pb.size = sizeof(in16k);
            ssize_t n = w->p_read(w->stream, &pb);
            if (n <= 0 || n > (ssize_t)pb.size || n % 4) {
                if (!g_stop) fprintf(stderr, "ERR:pal_capture_read_failed:%zd\n", n);
                break;
            }
            for (ssize_t i = 0; i < n / 4; i++) {
                out8k[i] = (int16_t)(((int32_t)in16k[i * 2] + (int32_t)in16k[i * 2 + 1]) / 2);
            }
            if (write_full(w->out_fd, out8k, (size_t)n / 2) <= 0) break;
        } else {
            pb.buffer = (uint8_t *)out8k;
            pb.size = sizeof(out8k);
            ssize_t n = w->p_read(w->stream, &pb);
            if (n <= 0 || n > (ssize_t)pb.size || n % 2) {
                if (!g_stop) fprintf(stderr, "ERR:pal_capture_read_failed:%zd\n", n);
                break;
            }
            if (write_full(w->out_fd, out8k, (size_t)n) <= 0) break;
        }
    }
    g_stop = 1;
    return NULL;
}

static struct pal_media_config make_pcm_config(unsigned int rate) {
    struct pal_media_config cfg;
    memset(&cfg, 0, sizeof(cfg));
    cfg.sample_rate = rate;
    cfg.bit_width = 16;
    cfg.aud_fmt_id = PAL_AUDIO_FMT_PCM_S16_LE;
    cfg.ch_info.channels = 1;
    cfg.ch_info.ch_map[0] = PAL_CHMAP_CHANNEL_C;
    return cfg;
}

int main(int argc, char **argv) {
    int slot = 0;
    unsigned int play_rate = 8000, cap_rate = 8000;
    int probe_only = 0;
    int self_test = 0;

    for (int i = 1; i < argc; i++) {
        if (strcmp(argv[i], "--probe") == 0) {
            probe_only = 1;
        } else if (strcmp(argv[i], "--self-test") == 0) {
            self_test = 1;
        } else if (strcmp(argv[i], "--slot") == 0 && i + 1 < argc) {
            slot = atoi(argv[++i]);
        } else if (strcmp(argv[i], "--play-rate") == 0 && i + 1 < argc) {
            play_rate = (unsigned int)atoi(argv[++i]);
        } else if (strcmp(argv[i], "--cap-rate") == 0 && i + 1 < argc) {
            cap_rate = (unsigned int)atoi(argv[++i]);
        } else if ((strcmp(argv[i], "--card") == 0 ||
                    strcmp(argv[i], "--play") == 0 ||
                    strcmp(argv[i], "--cap") == 0 ||
                    strcmp(argv[i], "--play-period") == 0 ||
                    strcmp(argv[i], "--cap-period") == 0) &&
                   i + 1 < argc) {
            i++;
        }
    }

    void *lib = dlopen("libpal.so", RTLD_NOW | RTLD_GLOBAL);
    if (!lib) {
        lib = dlopen("/opt/qti-audio/lib/libpal.so", RTLD_NOW | RTLD_GLOBAL);
    }
    if (!lib) {
        fprintf(stderr, "ERR:libpal_missing:%s\n", dlerror());
        return 2;
    }

    pal_init_fn p_init = (pal_init_fn)dlsym(lib, "pal_init");
    pal_stream_open_fn p_open = (pal_stream_open_fn)dlsym(lib, "pal_stream_open");
    pal_stream_start_fn p_start = (pal_stream_start_fn)dlsym(lib, "pal_stream_start");
    pal_stream_stop_fn p_stop = (pal_stream_stop_fn)dlsym(lib, "pal_stream_stop");
    pal_stream_close_fn p_close = (pal_stream_close_fn)dlsym(lib, "pal_stream_close");
    pal_stream_set_volume_fn p_set_vol = (pal_stream_set_volume_fn)dlsym(lib, "pal_stream_set_volume");
    pal_stream_read_fn p_read = (pal_stream_read_fn)dlsym(lib, "pal_stream_read");
    pal_stream_write_fn p_write = (pal_stream_write_fn)dlsym(lib, "pal_stream_write");
    if (!p_init || !p_open || !p_start || !p_stop || !p_close || !p_read || !p_write) {
        fprintf(stderr, "ERR:libpal_symbols_missing\n");
        _exit(2);
    }

    if (probe_only) {
        fprintf(stdout, "{\"ok\":true,\"libpal\":true,\"slot\":%d}\n", slot);
        fflush(stdout);
        _exit(0);
    }

    /* Isolate raw PCM / JSON stdout from libagm_pcm_plugin.so debug printf() calls. */
    int pcm_out_fd = dup(STDOUT_FILENO);
    if (pcm_out_fd < 0) { fprintf(stderr, "ERR:pcm_stdout_dup_failed\n"); return 3; }
    int devnull = open("/dev/null", O_WRONLY);
    if (devnull >= 0) {
        dup2(devnull, STDOUT_FILENO);
        close(devnull);
    }

    signal(SIGINT, on_signal);
    signal(SIGTERM, on_signal);
    signal(SIGPIPE, SIG_IGN);

    int32_t rc = p_init();
    if (rc != 0) {
        fprintf(stderr, "ERR:pal_init_failed:%d\n", rc);
        _exit(3);
    }

    /* 1. Start hostless cellular voice graph (VOICEMMODE1/2 <-> AUXPCM). */
    struct pal_stream_attributes_v1 vattr;
    memset(&vattr, 0, sizeof(vattr));
    vattr.type = PAL_STREAM_VOICE_CALL;
    vattr.info.voice_call_info.VSID = (slot == 1) ? VSID_VOICEMMODE2 : VSID_VOICEMMODE1;
    vattr.direction = PAL_AUDIO_INPUT_OUTPUT;
    vattr.in_media_config = make_pcm_config(cap_rate);
    vattr.out_media_config = make_pcm_config(play_rate);

    struct pal_device_v1 vdevs[2];
    memset(vdevs, 0, sizeof(vdevs));
    vdevs[0].id = PAL_DEVICE_OUT_SPEAKER;
    vdevs[0].config = vattr.out_media_config;
    vdevs[1].id = PAL_DEVICE_IN_SPEAKER_MIC;
    vdevs[1].config = vattr.in_media_config;

    pal_stream_handle_t *voice_h = NULL;
    rc = p_open(&vattr, 2, vdevs, 0, NULL, NULL, 0, &voice_h);
    if (rc != 0 || !voice_h) {
        fprintf(stderr, "ERR:pal_voice_open_failed:%d\n", rc);
        _exit(4);
    }
    rc = p_start(voice_h);
    if (rc != 0) {
        fprintf(stderr, "ERR:pal_voice_start_failed:%d\n", rc);
        p_close(voice_h);
        _exit(5);
    }
    if (p_set_vol) {
        struct pal_volume_data vol = {1, {{0x03, 1.0f}}};
        (void)p_set_vol(voice_h, &vol);
    }

    /* 2. Open incall downlink capture (PCM113 -> AP). */
    struct pal_device_v1 dummy_dev;
    memset(&dummy_dev, 0, sizeof(dummy_dev));

    struct pal_stream_attributes_v1 rattr;
    memset(&rattr, 0, sizeof(rattr));
    rattr.type = PAL_STREAM_VOICE_CALL_RECORD;
    rattr.info.voice_rec_info.record_direction = INCALL_RECORD_VOICE_DOWNLINK;
    rattr.direction = PAL_AUDIO_INPUT;
    rattr.in_media_config = make_pcm_config(cap_rate);

    pal_stream_handle_t *rec_h = NULL;
    rc = p_open(&rattr, 0, &dummy_dev, 0, NULL, NULL, 0, &rec_h);
    if (rc != 0 || !rec_h) {
        fprintf(stderr, "ERR:pal_record_open_failed:%d\n", rc);
        p_stop(voice_h);
        p_close(voice_h);
        _exit(6);
    }
    rc = p_start(rec_h);
    if (rc != 0) {
        fprintf(stderr, "ERR:pal_record_start_failed:%d\n", rc);
        p_close(rec_h);
        p_stop(voice_h);
        p_close(voice_h);
        _exit(7);
    }

    /* 3. Open incall uplink injection (AP -> PCM114). */
    struct pal_stream_attributes_v1 mattr;
    memset(&mattr, 0, sizeof(mattr));
    mattr.type = PAL_STREAM_VOICE_CALL_MUSIC;
    mattr.direction = PAL_AUDIO_OUTPUT;
    mattr.out_media_config = make_pcm_config(play_rate);

    pal_stream_handle_t *mus_h = NULL;
    rc = p_open(&mattr, 0, &dummy_dev, 0, NULL, NULL, 0, &mus_h);
    if (rc != 0 || !mus_h) {
        fprintf(stderr, "ERR:pal_music_open_failed:%d\n", rc);
        p_stop(rec_h);
        p_close(rec_h);
        p_stop(voice_h);
        p_close(voice_h);
        _exit(8);
    }
    rc = p_start(mus_h);
    if (rc != 0) {
        fprintf(stderr, "ERR:pal_music_start_failed:%d\n", rc);
        p_close(mus_h);
        p_stop(rec_h);
        p_close(rec_h);
        p_stop(voice_h);
        p_close(voice_h);
        _exit(9);
    }

    if (self_test) {
        dprintf(pcm_out_fd, "{\"ok\":true,\"voice_call\":true,\"incall_record\":true,\"incall_music\":true,\"slot\":%d}\n", slot);
        p_stop(mus_h);
        p_close(mus_h);
        p_stop(rec_h);
        p_close(rec_h);
        p_stop(voice_h);
        p_close(voice_h);
        _exit(0);
    }

    fprintf(stderr, "READY\n");
    fflush(stderr);

    struct worker_ctx uctx = {mus_h, p_write, p_read, play_rate, pcm_out_fd};
    struct worker_ctx dctx = {rec_h, p_write, p_read, cap_rate, pcm_out_fd};

    pthread_t ut, dt;
    pthread_create(&ut, NULL, uplink_thread, &uctx);
    pthread_create(&dt, NULL, downlink_thread, &dctx);
    pthread_join(ut, NULL);
    pthread_join(dt, NULL);

    p_stop(mus_h);
    p_close(mus_h);
    p_stop(rec_h);
    p_close(rec_h);
    p_stop(voice_h);
    p_close(voice_h);
    /* Avoid pal_deinit() hanging on PAL's background SSR thread at exit. */
    _exit(0);
}
