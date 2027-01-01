#include <stdio.h>
#include <stdlib.h>
#include <readline/history.h>
#include <readline/readline.h>

int main(void)
{
	char *line = readline("> ");

	if (line == NULL)
		return 1;
	add_history(line);
	puts(line);
	free(line);
	return 0;
}
