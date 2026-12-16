#include <3ds.h>
#include <stdio.h>

int main(int argc, char *argv[]) {
	gfxInitDefault();
	consoleInit(GFX_TOP, NULL);

	printf("Hello from Revivetendo!\n\n");
	printf("Edit source/main.c and revivetendo-app-meta.xml,\n");
	printf("then sync + build from your app's page.\n\n");
	printf("Press START to exit.\n");

	while (aptMainLoop()) {
		hidScanInput();
		if (hidKeysDown() & KEY_START) break;

		gspWaitForVBlank();
		gfxFlushBuffers();
		gfxSwapBuffers();
	}

	gfxExit();
	return 0;
}
