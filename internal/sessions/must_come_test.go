package sessions

import "time"

// mustCome is how long a test waits for something that has to happen. It only
// ends a test that hangs, so it is far above anything a slow machine needs. Do
// not use it where the program would put a fault right by itself within the
// minute: hold the time there, or look at the state instead of waiting.
const mustCome = time.Minute
