"""An actual GTK window. The file is an independent check for duplicate clicks."""
from ctypes import CDLL, CFUNCTYPE, c_void_p

gtk = CDLL("libgtk-3.so.0")
gtk.gtk_init(None, None)
gtk.gtk_window_new.restype = gtk.gtk_button_new_with_label.restype = c_void_p
window = c_void_p(gtk.gtk_window_new(0))
gtk.gtk_window_set_title(window, b"Lune verification")
gtk.gtk_window_set_default_size(window, 340, 180)
button = c_void_p(gtk.gtk_button_new_with_label(b"Confirm"))
gtk.gtk_container_add(window, button)


@CFUNCTYPE(None, c_void_p, c_void_p)
def clicked(*_):
    gtk.gtk_button_set_label(button, b"Confirmed")
    with open("/tmp/clicks", "a") as receipt:
        receipt.write("ok")


gtk.g_signal_connect_data(button, b"clicked", clicked, None, None, 0)
gtk.gtk_widget_show_all(window)
gtk.gtk_main()
