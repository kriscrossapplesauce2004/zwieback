/*
 * zwieback's EGL shim for ChromeOS's Mali driver.
 *
 * ChromeOS ships libmali built for Chrome, which renders surfaceless into
 * dma-buf images: its EGL has no platform extensions at all. Smithay-based
 * compositors (Denial) open their display with
 * eglGetPlatformDisplay(EGL_PLATFORM_GBM_KHR, gbm_device) and from then on
 * only use surfaceless contexts and dma-buf EGLImages, which libmali does
 * support. So this library advertises the GBM platform, answers it with
 * libmali's default display, and leaves everything else to libmali, which is
 * a DT_NEEDED dependency: dlsym() on this library falls through to it.
 *
 * Installed as libEGL.so.1 in /usr/local/lib/zwieback-mali, which the
 * session puts on LD_LIBRARY_PATH, next to a copy of the host's own
 * libmali.so.0. ZWIEBACK_EGL_DEBUG=1 logs each call.
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef void *EGLDisplay;
typedef int32_t EGLint;
typedef unsigned int EGLenum;
typedef intptr_t EGLAttrib;
typedef void (*eglproc)(void);

#define EGL_NO_DISPLAY ((EGLDisplay)0)
#define EGL_DEFAULT_DISPLAY ((void *)0)
#define EGL_EXTENSIONS 0x3055
#define EGL_PLATFORM_GBM_KHR 0x31D7 /* same value as EGL_PLATFORM_GBM_MESA */

#define EXPORT __attribute__((visibility("default")))

static void *mali;
static pthread_once_t mali_once = PTHREAD_ONCE_INIT;

static int debug(void) {
	static int d = -1;
	if (d < 0)
		d = getenv("ZWIEBACK_EGL_DEBUG") != NULL;
	return d;
}

#define LOG(...)                                                     \
	do {                                                         \
		if (debug())                                         \
			fprintf(stderr, "zwieback-egl: " __VA_ARGS__); \
	} while (0)

static void load_mali(void) {
	mali = dlopen("libmali.so.0", RTLD_NOW | RTLD_GLOBAL);
	if (!mali)
		fprintf(stderr, "zwieback-egl: cannot load libmali.so.0: %s\n", dlerror());
}

static void *real(const char *name) {
	pthread_once(&mali_once, load_mali);
	return mali ? dlsym(mali, name) : NULL;
}

static EGLDisplay default_display(const char *why) {
	EGLDisplay (*get)(void *) = (EGLDisplay(*)(void *))real("eglGetDisplay");
	EGLDisplay d = get ? get(EGL_DEFAULT_DISPLAY) : EGL_NO_DISPLAY;
	static int said;
	if (!said) {
		said = 1;
		fprintf(stderr, "zwieback-egl: %s -> libmali default display %p\n", why, d);
	}
	return d;
}

/*
 * The session sets LD_LIBRARY_PATH to this library's directory so that the
 * compositor finds it. The compositor's children (Xwayland, apps) must not
 * inherit that: libmali can't do their Wayland or X11 EGL, while Mesa's
 * software path can. ld.so has already read the variable by now, so drop it.
 * unsetenv() edits environ in place, which is the least racy option if other
 * threads are already up.
 */
#ifndef ZWIEBACK_MALI_DIR
#define ZWIEBACK_MALI_DIR "/usr/local/lib/zwieback-mali"
#endif

__attribute__((constructor)) static void scrub_library_path(void) {
	const char *p = getenv("LD_LIBRARY_PATH");
	if (p && !strcmp(p, ZWIEBACK_MALI_DIR))
		unsetenv("LD_LIBRARY_PATH");
}

/* ---- client extensions ---- */

static char *client_ext;
static pthread_once_t ext_once = PTHREAD_ONCE_INIT;

static int has_token(const char *list, const char *tok) {
	size_t n = strlen(tok);
	for (const char *p = list; (p = strstr(p, tok)); p += n)
		if ((p == list || p[-1] == ' ') && (p[n] == ' ' || p[n] == '\0'))
			return 1;
	return 0;
}

static void build_client_ext(void) {
	const char *(*q)(EGLDisplay, EGLint) =
		(const char *(*)(EGLDisplay, EGLint))real("eglQueryString");
	const char *base = q ? q(EGL_NO_DISPLAY, EGL_EXTENSIONS) : NULL;
	static const char *add[] = {"EGL_EXT_platform_base", "EGL_KHR_platform_gbm",
				    "EGL_MESA_platform_gbm"};
	size_t len = (base ? strlen(base) : 0) + 1;
	for (size_t i = 0; i < sizeof add / sizeof *add; i++)
		len += strlen(add[i]) + 1;
	client_ext = calloc(1, len);
	if (!client_ext)
		return;
	if (base)
		strcpy(client_ext, base);
	for (size_t i = 0; i < sizeof add / sizeof *add; i++) {
		if (has_token(client_ext, add[i]))
			continue;
		if (client_ext[0])
			strcat(client_ext, " ");
		strcat(client_ext, add[i]);
	}
	LOG("client extensions: %s\n", client_ext);
}

EXPORT const char *eglQueryString(EGLDisplay dpy, EGLint name) {
	if (dpy == EGL_NO_DISPLAY && name == EGL_EXTENSIONS) {
		pthread_once(&ext_once, build_client_ext);
		return client_ext;
	}
	const char *(*q)(EGLDisplay, EGLint) =
		(const char *(*)(EGLDisplay, EGLint))real("eglQueryString");
	return q ? q(dpy, name) : NULL;
}

/* ---- displays ---- */

EXPORT EGLDisplay eglGetDisplay(void *native) {
	LOG("eglGetDisplay(%p)\n", native);
	if (native == EGL_DEFAULT_DISPLAY)
		return default_display("eglGetDisplay");
	/* A wl_display or gbm_device: this libmali has no native display types
	 * and would misread it. No display beats a crash; the caller can fall
	 * back to software. */
	return EGL_NO_DISPLAY;
}

EXPORT EGLDisplay eglGetPlatformDisplay(EGLenum platform, void *native, const EGLAttrib *attrib) {
	LOG("eglGetPlatformDisplay(%#x, %p)\n", platform, native);
	if (platform == EGL_PLATFORM_GBM_KHR)
		return default_display("GBM platform display");
	EGLDisplay (*f)(EGLenum, void *, const EGLAttrib *) =
		(EGLDisplay(*)(EGLenum, void *, const EGLAttrib *))real("eglGetPlatformDisplay");
	return f ? f(platform, native, attrib) : EGL_NO_DISPLAY;
}

EXPORT EGLDisplay eglGetPlatformDisplayEXT(EGLenum platform, void *native, const EGLint *attrib) {
	LOG("eglGetPlatformDisplayEXT(%#x, %p)\n", platform, native);
	if (platform == EGL_PLATFORM_GBM_KHR)
		return default_display("GBM platform display");
	eglproc (*gpa)(const char *) = (eglproc(*)(const char *))real("eglGetProcAddress");
	EGLDisplay (*f)(EGLenum, void *, const EGLint *) =
		gpa ? (EGLDisplay(*)(EGLenum, void *, const EGLint *))gpa("eglGetPlatformDisplayEXT") : NULL;
	return f ? f(platform, native, attrib) : EGL_NO_DISPLAY;
}

/* ---- proc addresses ---- */

EXPORT eglproc eglGetProcAddress(const char *name) {
	if (!name)
		return NULL;
	if (!strcmp(name, "eglGetPlatformDisplayEXT"))
		return (eglproc)eglGetPlatformDisplayEXT;
	if (!strcmp(name, "eglGetPlatformDisplay"))
		return (eglproc)eglGetPlatformDisplay;
	if (!strcmp(name, "eglGetDisplay"))
		return (eglproc)eglGetDisplay;
	if (!strcmp(name, "eglQueryString"))
		return (eglproc)eglQueryString;
	if (!strcmp(name, "eglGetProcAddress"))
		return (eglproc)eglGetProcAddress;
	eglproc (*gpa)(const char *) = (eglproc(*)(const char *))real("eglGetProcAddress");
	eglproc p = gpa ? gpa(name) : NULL;
	if (!p) /* core GL/EGL entry points, if libmali won't hand them out */
		p = (eglproc)real(name);
	if (!p)
		LOG("eglGetProcAddress(%s) = NULL\n", name);
	return p;
}
