#include <math.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>

/* Binds libc, libm and libpthread symbols from the headers of the toolchain. */
static void *run(void *argument)
{
	printf("%f %ld\n", sqrt(atof(argument)), strtol(argument, NULL, 10));
	return NULL;
}

int main(int argc, char **argv)
{
	pthread_t thread;

	if (pthread_create(&thread, NULL, run, argv[argc - 1]) != 0)
		return 1;
	return pthread_join(thread, NULL);
}
