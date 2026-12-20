package main

// fionread is the ioctl that reports the bytes queued in a pipe:
// FIONREAD from <sys/filio.h>, _IOR('f', 127, int). x/sys/unix does not
// export it for darwin. The guest is Linux; darwin builds run the tests.
const fionread = 0x4004667f
