package astiav

//#include <libavutil/hwcontext.h>
import "C"

type HardwareFrameTransferDirectionirection uint32

const (
	// TransferDirectionInput is the transfer direction for input frames.
	FrameTransferDirectionFrom = HardwareFrameTransferDirectionirection(C.AV_HWFRAME_TRANSFER_DIRECTION_FROM)
	FrameTransferDirectionTo   = HardwareFrameTransferDirectionirection(C.AV_HWFRAME_TRANSFER_DIRECTION_TO)
)
