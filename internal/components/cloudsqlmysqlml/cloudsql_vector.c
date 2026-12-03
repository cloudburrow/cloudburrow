/*
 * Cloud SQL for MySQL's vector search (#2453): the loadable functions
 * string_to_vector, vector_to_string, vector_distance, cosine_distance,
 * dot_product, l2_squared_distance and approx_distance, as
 * docs.cloud.google.com/sql/docs/mysql/functions, work-with-vectors and
 * search-filter-vector-embeddings give them (read 2026-12-03). A vector is
 * stored as Cloud SQL 8.0/8.4 stores it, in a VARBINARY column: one
 * float32 per dimension (4 bytes each, little-endian).
 *
 * Written for CloudBurrow (Apache-2.0). It includes no MySQL header: the
 * loadable function interface's two structures are declared here from
 * MySQL's documented ABI ("Adding a Loadable Function", MySQL 8.0/8.4
 * reference manual), as cloudsql_ml.c declares them, so nothing of
 * MySQL's GPL sources is copied.
 */
#include <ctype.h>
#include <math.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>

enum Item_result { INVALID_RESULT = -1, STRING_RESULT = 0, REAL_RESULT, INT_RESULT, ROW_RESULT, DECIMAL_RESULT };

typedef struct UDF_ARGS {
	unsigned int arg_count;
	enum Item_result *arg_type;
	char **args;
	unsigned long *lengths;
	char *maybe_null;
	char **attributes;
	unsigned long *attribute_lengths;
	void *extension;
} UDF_ARGS;

typedef struct UDF_INIT {
	bool maybe_null;
	unsigned int decimals;
	unsigned long max_length;
	char *ptr;
	bool const_item;
	void *extension;
} UDF_INIT;

/* mysqld's my_message, as cloudsql_ml.c uses it: the statement fails with
 * str as its message. Weak, so the library loads where it is absent. */
extern void cloudsql_vec_message(unsigned int my_err, const char *str, int my_flags) __asm__("_Z10my_messagejPKci")
    __attribute__((weak));

/* ER_WRONG_ARGUMENTS: "Incorrect arguments to %s". */
#define VEC_ERRNO 1210
/* Cloud SQL 8.0/8.4: "restricted to 16,000 dimensions". */
#define VEC_MAX_DIMS 16000
#define VEC_ERRMSG 512

static void vec_fail(const char *msg, unsigned char *error) {
	if (cloudsql_vec_message)
		cloudsql_vec_message(VEC_ERRNO, msg, 0);
	*error = 1;
}

/* A vector's dimensions are its bytes over 4; -1 when it is not a whole
 * number of float32 values or has too many. */
static long vec_dims(unsigned long n) {
	if (n % 4 != 0 || n / 4 > VEC_MAX_DIMS)
		return -1;
	return (long)(n / 4);
}

static float vec_at(const char *p, long i) {
	const unsigned char *b = (const unsigned char *)p + 4 * i;
	uint32_t u = (uint32_t)b[0] | (uint32_t)b[1] << 8 | (uint32_t)b[2] << 16 | (uint32_t)b[3] << 24;
	float f;
	memcpy(&f, &u, 4);
	return f;
}

static void vec_put(char *p, long i, float f) {
	uint32_t u;
	memcpy(&u, &f, 4);
	unsigned char *b = (unsigned char *)p + 4 * i;
	b[0] = u & 0xff;
	b[1] = (u >> 8) & 0xff;
	b[2] = (u >> 16) & 0xff;
	b[3] = (u >> 24) & 0xff;
}

static bool all_strings(UDF_ARGS *args, unsigned int from, unsigned int to) {
	for (unsigned int i = from; i < to && i < args->arg_count; i++)
		args->arg_type[i] = STRING_RESULT;
	return true;
}

/* ---- string_to_vector(string) ---- */

bool string_to_vector_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 1) {
		snprintf(message, VEC_ERRMSG, "string_to_vector takes one argument");
		return true;
	}
	all_strings(args, 0, 1);
	initid->maybe_null = true;
	initid->max_length = 4 * VEC_MAX_DIMS;
	initid->ptr = malloc(4 * VEC_MAX_DIMS);
	if (!initid->ptr) {
		snprintf(message, VEC_ERRMSG, "string_to_vector: out of memory");
		return true;
	}
	return false;
}

void string_to_vector_deinit(UDF_INIT *initid) { free(initid->ptr); }

char *string_to_vector(UDF_INIT *initid, UDF_ARGS *args, char *result, unsigned long *length, unsigned char *is_null,
		       unsigned char *error) {
	(void)result;
	const char *s = args->args[0];
	/* An empty string is NULL: mysqld evaluates the function once while
	 * it prepares a statement whose argument is a parameter, with the
	 * parameter not yet bound and empty. */
	if (!s || args->lengths[0] == 0) {
		*is_null = 1;
		return NULL;
	}
	unsigned long n = args->lengths[0], i = 0;
	char num[64];
	long d = 0;
	while (i < n && isspace((unsigned char)s[i]))
		i++;
	if (i >= n || s[i] != '[')
		goto bad;
	i++;
	while (i < n && isspace((unsigned char)s[i]))
		i++;
	if (i < n && s[i] == ']') {
		i++;
		goto end;
	}
	for (;;) {
		while (i < n && isspace((unsigned char)s[i]))
			i++;
		unsigned long st = i;
		while (i < n && s[i] != ',' && s[i] != ']' && !isspace((unsigned char)s[i]))
			i++;
		if (i == st || i - st >= sizeof num)
			goto bad;
		memcpy(num, s + st, i - st);
		num[i - st] = 0;
		char *e;
		float f = strtof(num, &e);
		if (*e != 0 || !isfinite(f))
			goto bad;
		if (d >= VEC_MAX_DIMS) {
			vec_fail("string_to_vector: a vector has at most 16000 dimensions", error);
			return NULL;
		}
		vec_put(initid->ptr, d++, f);
		while (i < n && isspace((unsigned char)s[i]))
			i++;
		if (i < n && s[i] == ',') {
			i++;
			continue;
		}
		if (i < n && s[i] == ']') {
			i++;
			break;
		}
		goto bad;
	}
end:
	while (i < n && isspace((unsigned char)s[i]))
		i++;
	if (i != n || d == 0)
		goto bad;
	*length = 4 * d;
	return initid->ptr;
bad:
	vec_fail("string_to_vector: the argument is not a vector of the form '[1,2,3]'", error);
	return NULL;
}

/* ---- vector_to_string(vector) ---- */

bool vector_to_string_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 1) {
		snprintf(message, VEC_ERRMSG, "vector_to_string takes one argument");
		return true;
	}
	all_strings(args, 0, 1);
	initid->maybe_null = true;
	initid->max_length = 2 + 17 * VEC_MAX_DIMS;
	initid->ptr = malloc(initid->max_length + 1);
	if (!initid->ptr) {
		snprintf(message, VEC_ERRMSG, "vector_to_string: out of memory");
		return true;
	}
	return false;
}

void vector_to_string_deinit(UDF_INIT *initid) { free(initid->ptr); }

/* fmt_float writes f's shortest decimal form that reads back as f. */
static int fmt_float(char *out, size_t cap, float f) {
	for (int p = 1; p <= 9; p++) {
		int w = snprintf(out, cap, "%.*g", p, (double)f);
		if (strtof(out, NULL) == f)
			return w;
	}
	return snprintf(out, cap, "%.9g", (double)f);
}

char *vector_to_string(UDF_INIT *initid, UDF_ARGS *args, char *result, unsigned long *length, unsigned char *is_null,
		       unsigned char *error) {
	(void)result;
	if (!args->args[0]) {
		*is_null = 1;
		return NULL;
	}
	long d = vec_dims(args->lengths[0]);
	if (d <= 0) {
		vec_fail("vector_to_string: the argument is not a vector", error);
		return NULL;
	}
	char *o = initid->ptr;
	size_t w = 0;
	o[w++] = '[';
	for (long i = 0; i < d; i++) {
		if (i)
			o[w++] = ',';
		w += (size_t)fmt_float(o + w, 17, vec_at(args->args[0], i));
	}
	o[w++] = ']';
	*length = w;
	return o;
}

/* ---- distances ---- */

enum measure { M_NONE = 0, M_L2 = 1, M_COSINE, M_DOT };

/* parse_measure reads the distance_measure (and num_leaves_to_search)
 * of an options string such as 'distance_measure=cosine,num_leaves_to_search=10'.
 * It returns M_NONE when the option is absent and -1 when the string is
 * not valid. */
static int parse_measure(const char *s, unsigned long n, bool approx) {
	int m = M_NONE;
	char buf[256];
	if (n >= sizeof buf)
		return -1;
	memcpy(buf, s, n);
	buf[n] = 0;
	char *save = NULL;
	for (char *tok = strtok_r(buf, ",", &save); tok; tok = strtok_r(NULL, ",", &save)) {
		char *eq = strchr(tok, '=');
		if (!eq)
			return -1;
		*eq = 0;
		char *k = tok, *v = eq + 1;
		while (isspace((unsigned char)*k))
			k++;
		for (char *e = k + strlen(k); e > k && isspace((unsigned char)e[-1]); e--)
			e[-1] = 0;
		while (isspace((unsigned char)*v))
			v++;
		for (char *e = v + strlen(v); e > v && isspace((unsigned char)e[-1]); e--)
			e[-1] = 0;
		if (strcasecmp(k, "distance_measure") == 0) {
			if (strcasecmp(v, "l2_squared") == 0 || strcasecmp(v, "l2_squared_distance") == 0)
				m = M_L2;
			else if (strcasecmp(v, "cosine") == 0 || strcasecmp(v, "cosine_distance") == 0)
				m = M_COSINE;
			else if (strcasecmp(v, "dot_product") == 0)
				m = M_DOT;
			else
				return -1;
		} else if (approx && strcasecmp(k, "num_leaves_to_search") == 0) {
			char *e;
			long l = strtol(v, &e, 10);
			if (*v == 0 || *e != 0 || l < 1)
				return -1;
		} else {
			return -1;
		}
	}
	return m;
}

static bool dist_init(UDF_INIT *initid, UDF_ARGS *args, char *message, const char *name, unsigned int min,
		      unsigned int max) {
	if (args->arg_count < min || args->arg_count > max) {
		if (min == max)
			snprintf(message, VEC_ERRMSG, "%s takes %u arguments", name, min);
		else
			snprintf(message, VEC_ERRMSG, "%s takes %u or %u arguments", name, min, max);
		return true;
	}
	all_strings(args, 0, args->arg_count);
	initid->maybe_null = true;
	initid->decimals = 31;
	return false;
}

/* distance computes measure m between args 0 and 1. */
static double distance(const char *name, UDF_ARGS *args, int m, unsigned char *is_null, unsigned char *error) {
	char msg[VEC_ERRMSG];
	if (!args->args[0] || !args->args[1]) {
		*is_null = 1;
		return 0;
	}
	long a = vec_dims(args->lengths[0]), b = vec_dims(args->lengths[1]);
	if (a <= 0 || b <= 0) {
		snprintf(msg, sizeof msg, "%s: an argument is not a vector", name);
		vec_fail(msg, error);
		return 0;
	}
	if (a != b) {
		snprintf(msg, sizeof msg, "%s: the vectors have different dimensions (%ld and %ld)", name, a, b);
		vec_fail(msg, error);
		return 0;
	}
	double dot = 0, na = 0, nb = 0, l2 = 0;
	for (long i = 0; i < a; i++) {
		double x = vec_at(args->args[0], i), y = vec_at(args->args[1], i);
		dot += x * y;
		na += x * x;
		nb += y * y;
		l2 += (x - y) * (x - y);
	}
	switch (m) {
	case M_COSINE:
		if (na == 0 || nb == 0) {
			*is_null = 1;
			return 0;
		}
		return 1 - dot / (sqrt(na) * sqrt(nb));
	case M_DOT:
		return dot;
	default:
		return l2;
	}
}

bool cosine_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "cosine_distance", 2, 2); }
double cosine_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	return distance("cosine_distance", a, M_COSINE, is_null, error);
}

bool dot_product_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "dot_product", 2, 2); }
double dot_product(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	return distance("dot_product", a, M_DOT, is_null, error);
}

bool l2_squared_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) {
	return dist_init(i, a, m, "l2_squared_distance", 2, 2);
}
double l2_squared_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	return distance("l2_squared_distance", a, M_L2, is_null, error);
}

/* vector_distance(v1, v2[, 'distance_measure=...']): l2_squared by default. */
bool vector_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "vector_distance", 2, 3); }
double vector_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	int m = M_L2;
	if (a->arg_count == 3 && a->args[2]) {
		m = parse_measure(a->args[2], a->lengths[2], false);
		if (m < 0) {
			vec_fail("vector_distance: the options are not valid; distance_measure is one of l2_squared, cosine and dot_product",
				 error);
			return 0;
		}
		if (m == M_NONE)
			m = M_L2;
	}
	return distance("vector_distance", a, m, is_null, error);
}

/* approx_distance(column, query, 'distance_measure=...[,num_leaves_to_search=N]'):
 * distance_measure is required. CloudBurrow serves it as an exact scan,
 * the search Cloud SQL itself falls back to without a vector index; the
 * dot product's distance is its negation, so that the nearest rows sort
 * first. */
bool approx_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "approx_distance", 3, 3); }
double approx_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	int m = a->args[2] ? parse_measure(a->args[2], a->lengths[2], true) : M_NONE;
	if (m <= 0) {
		vec_fail("approx_distance: the options need distance_measure, one of l2_squared, cosine and dot_product", error);
		return 0;
	}
	double d = distance("approx_distance", a, m, is_null, error);
	return m == M_DOT ? -d : d;
}
