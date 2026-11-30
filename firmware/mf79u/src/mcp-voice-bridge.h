/* Included by the SIP gateway, which owns the fixed PCM2 endpoint. This
 * socket is a local call leg. Its owner must stay connected for the call. */
#include <sys/un.h>

#ifndef MF79U_MCP_VOICE_SOCKET
#define MF79U_MCP_VOICE_SOCKET "/dev/.mf79u-mcp-voice.sock"
#endif

static void mcp_listen(void) {
    struct sockaddr_un address={.sun_family=AF_UNIX,.sun_path=MF79U_MCP_VOICE_SOCKET};
    struct stat existing;
    if(!lstat(address.sun_path,&existing)) {
        if(!S_ISSOCK(existing.st_mode) || existing.st_uid!=geteuid())return;
        int probe=socket(AF_UNIX,SOCK_SEQPACKET|SOCK_NONBLOCK,0);
        if(probe<0)return;
        int result=connect(probe,(struct sockaddr *)&address,sizeof(address)),error=errno;
        close(probe);
        if(!result || error!=ECONNREFUSED || unlink(address.sun_path))return;
    } else if(errno!=ENOENT)return;

    int fd=socket(AF_UNIX,SOCK_SEQPACKET|SOCK_NONBLOCK|SOCK_CLOEXEC,0);
    if(fd<0)return;
    mode_t old=umask(0177);
    int result=bind(fd,(struct sockaddr *)&address,sizeof(address));
    umask(old);
    if(result){close(fd);return;}
    if(listen(fd,2)){close(fd);unlink(address.sun_path);return;}
    mcp_listener=fd;
}

static void mcp_disconnect(void) {
    if(mcp_peer>=0){close(mcp_peer);mcp_peer=-1;}
    if(mcp_state==MCP_IDLE || mcp_state==MCP_CLEARING)return;
    mcp_state=MCP_CLEARING;
    puts("MCP_HANGUP");
    status_file();
}

static void mcp_status(const char *status) {
    if(mcp_peer<0)return;
    size_t length=strlen(status);
    if(send(mcp_peer,status,length,MSG_DONTWAIT|MSG_NOSIGNAL)!=(ssize_t)length)mcp_disconnect();
}

static int mcp_native_event(const char *line) {
    if(strncmp(line,"MCP_",4))return 0;
    line+=4;
    if(!strcmp(line,"ACCEPTED") && mcp_state==MCP_REQUESTED) {
        mcp_state=MCP_DIALING;
        mcp_status("DIALING");
    } else if(!strcmp(line,"ALERT") && mcp_state==MCP_DIALING)mcp_status("RINGING");
    else if(!strcmp(line,"CONNECTED") && mcp_state==MCP_DIALING) {
        mcp_state=MCP_CONNECTED;
        mcp_status("CONNECTED");
    } else if(!strcmp(line,"ENDED") || !strcmp(line,"REJECTED")) {
        mcp_state=MCP_IDLE;
        mcp_status(line);
        mcp_disconnect();
        status_file();
    }
    return 1;
}

static void mcp_poll(void) {
    unsigned char packet[645];
    if(mcp_listener<0)return;
    int fd=accept(mcp_listener,NULL,NULL);
    if(fd>=0) {
        if(mcp_peer>=0 || mcp_state!=MCP_IDLE || call!=PJSUA_INVALID_ID) {
            (void)send(fd,"BUSY",4,MSG_DONTWAIT|MSG_NOSIGNAL);
            close(fd);
        } else {
            mcp_peer=fd;
            if(fcntl(fd,F_SETFD,FD_CLOEXEC)){mcp_disconnect();return;}
        }
    }
    if(mcp_peer<0)return;
    for(unsigned i=0;i<8;i++) {
        ssize_t length=recv(mcp_peer,packet+4,sizeof(packet)-4,MSG_DONTWAIT|MSG_TRUNC);
        if(length<0 && (errno==EAGAIN || errno==EINTR))break;
        if(length==640 && mcp_state==MCP_CONNECTED) {
            memcpy(packet,"PCM2",4);
            (void)sendto(tx,packet,644,MSG_DONTWAIT,(struct sockaddr *)&native_pcm,sizeof(native_pcm));
        } else if(mcp_state==MCP_IDLE && length>=9 && length<=21 && !memcmp(packet+4,"DIAL +",6) &&
                  !memchr(packet+4,0,(size_t)length)) {
            packet[4+length]=0;
            if(!sip_phone((char *)packet+9) || !sip_active || !ready || call!=PJSUA_INVALID_ID) {
                mcp_status("REJECTED");mcp_disconnect();return;
            }
            mcp_state=MCP_REQUESTED;
            printf("MCP_DIAL %s\n",packet+9);
            status_file();
        } else {mcp_disconnect();return;}
    }
    if(mcp_state==MCP_IDLE || call!=PJSUA_INVALID_ID)return;
    for(unsigned i=0;i<16;i++) {
        ssize_t length=recv(rx,packet,sizeof(packet),MSG_DONTWAIT);
        if(length<0)break;
        if(mcp_state==MCP_CONNECTED && length==644 && !memcmp(packet,"PCM2",4))
            (void)send(mcp_peer,packet+4,640,MSG_DONTWAIT|MSG_NOSIGNAL);
    }
}
